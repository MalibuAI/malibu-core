package router

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-relayblind"
)

// stopAtMarkerWriter is a buyer connection that is lost at the first write
// containing marker. Everything before that write was delivered.
type stopAtMarkerWriter struct {
	*httptest.ResponseRecorder
	marker string
}

func (w *stopAtMarkerWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.marker) {
		return 0, errors.New("client connection lost")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *stopAtMarkerWriter) Flush() {
	w.ResponseRecorder.Flush()
}

// sealedStreamFrame is an encrypted stream frame whose sealed payload is
// payloadBytes long, followed by the 16-byte tag.
func sealedStreamFrame(t *testing.T, seq uint64, final bool, fill byte, payloadBytes int) string {
	const tagBytes = 16
	t.Helper()
	raw, err := json.Marshal(relayblind.PrivacyFrame{
		Object: relayblind.PrivacyFrameObject, Version: relayblind.PrivacyResponseVersion, Seq: seq, Final: final,
		Ciphertext: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{fill}, payloadBytes+tagBytes)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestOpaqueStreamFrameDeliveredTokens(t *testing.T) {
	for _, tc := range []struct {
		payload int
		final   bool
		want    int64
	}{
		{payload: 0, want: 1},
		{payload: 20, want: 1},
		{payload: 256, want: 1},
		{payload: 511, want: 1},
		{payload: 512, want: 2},
		{payload: 1280, want: 5},
		{payload: 256, final: true, want: 1},
	} {
		tokens, final := opaqueStreamFrameDeliveredTokens(sealedStreamFrame(t, 0, tc.final, 'A', tc.payload))
		if tokens != tc.want || final != tc.final {
			t.Fatalf("payload %d final %v: got tokens=%d final=%v, want %d", tc.payload, tc.final, tokens, final, tc.want)
		}
	}
	for _, data := range []string{"", "[DONE]", `{"object":"chat.completion.chunk","final":true,"choices":[]}`} {
		if tokens, final := opaqueStreamFrameDeliveredTokens(data); tokens != 0 || final {
			t.Fatalf("%q: got tokens=%d final=%v, want 0 and false", data, tokens, final)
		}
	}
}

// A privacy-class stream that ends before its terminal marker bills a
// delivered-size lower bound of the frames the buyer received, or the
// provider-reported usage once that has arrived. A stream that completes
// bills the provider-reported usage.
func TestPrivacyStreamBillsDeliveredOutputWhenItEndsEarly(t *testing.T) {
	lostFrameMarker := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{'B'}, 12))
	const usageMarker = `"completion_tokens":6`
	usage := "data: {\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":6,\"total_tokens\":10}}\n\n"
	stream := func(frames ...string) string {
		var b strings.Builder
		for _, frame := range frames {
			b.WriteString("data: " + frame + "\n\n")
		}
		return b.String() + usage + "data: [DONE]\n\n"
	}
	// The fixture reserves 8 output tokens.
	for _, tc := range []struct {
		name, account  string
		upstream       string
		stopAt         string
		wantCompletion int64
	}{
		{
			name: "one small frame delivered", account: "privacy-early-small", stopAt: lostFrameMarker,
			upstream:       stream(sealedStreamFrame(t, 0, false, 'A', 256), sealedStreamFrame(t, 1, false, 'B', 256), sealedStreamFrame(t, 2, true, 'A', 256)),
			wantCompletion: 1,
		},
		{
			name: "one large frame delivered", account: "privacy-early-large", stopAt: lostFrameMarker,
			upstream:       stream(sealedStreamFrame(t, 0, false, 'A', 1280), sealedStreamFrame(t, 1, false, 'B', 256), sealedStreamFrame(t, 2, true, 'A', 256)),
			wantCompletion: 5,
		},
		{
			name: "delivered size above the reserved output", account: "privacy-early-capped", stopAt: lostFrameMarker,
			upstream:       stream(sealedStreamFrame(t, 0, false, 'A', 4096), sealedStreamFrame(t, 1, false, 'B', 256), sealedStreamFrame(t, 2, true, 'A', 256)),
			wantCompletion: 8,
		},
		{
			name: "usage arrived before the buyer left", account: "privacy-early-usage", stopAt: usageMarker,
			upstream:       stream(sealedStreamFrame(t, 0, false, 'A', 256), sealedStreamFrame(t, 1, true, 'A', 256)),
			wantCompletion: 6,
		},
		{
			name: "stream completes with usage", account: "privacy-complete",
			upstream:       stream(sealedStreamFrame(t, 0, false, 'A', 1280), sealedStreamFrame(t, 1, true, 'A', 256)),
			wantCompletion: 6,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := privacyReservationFixture(t, true)
			raw := pilotEnvelopeFixture(t, res)
			digest := sha256.Sum256(raw)
			digestText := base64.RawURLEncoding.EncodeToString(digest[:])
			upstream, _ := privacyCoordinator(t, res, raw, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(relayBlindValidatedHeader, digestText)
				setPrivacyChatEcho(w, privacyCoordinatorVerifiedAt)
				w.Header().Set(settlementModeHeader, "observe")
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, tc.upstream)
			})
			h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				enablePrivacy(c)
				c.Coordinator.BuyerURL = upstream.URL
			})
			key := createAccountAndKey(t, store, cfg, tc.account)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+key)
			for name, value := range privacyChatHeaders() {
				req.Header.Set(name, value)
			}
			rec := httptest.NewRecorder()
			var w http.ResponseWriter = rec
			if tc.stopAt != "" {
				w = &stopAtMarkerWriter{ResponseRecorder: rec, marker: tc.stopAt}
			}
			h.ServeHTTP(w, req)

			body := rec.Body.String()
			if !strings.Contains(body, relayblind.PrivacyFrameObject) {
				t.Fatalf("no frame delivered: %d body bytes", len(body))
			}
			if tc.stopAt != "" && strings.Contains(body, tc.stopAt) {
				t.Fatal("a line after the lost connection was delivered")
			}
			outcome, _, completion, _ := usageEventOutcomeAndTokens(t, dbPath, tc.account)
			if completion != tc.wantCompletion {
				t.Fatalf("outcome=%q completion=%d, want completion %d", outcome, completion, tc.wantCompletion)
			}
			if tc.stopAt != "" && outcome != "client_disconnect" {
				t.Fatalf("outcome=%q, want client_disconnect", outcome)
			}
		})
	}
}

func TestRoutedPlainTextChunk(t *testing.T) {
	for _, tc := range []struct {
		name, chunk string
		plain       int64
		usage, fin  bool
	}{
		{name: "content", chunk: `{"choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`, plain: 5},
		{name: "reasoning text", chunk: `{"choices":[{"index":0,"delta":{"reasoning_content":"abcd"}}]}`, plain: 4},
		{name: "tool call arguments and name only", chunk: `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0123456789","type":"function","function":{"name":"get","arguments":"{\"a\":1}"}}]}}]}`, plain: 3 + 7},
		{name: "thinking text without signature", chunk: `{"choices":[{"index":0,"delta":{"thinking_blocks":[{"type":"thinking","thinking":"abc","signature":"0123456789abcdef"}]}}]}`, plain: 3},
		{name: "finish", chunk: `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, fin: true},
		{name: "null finish", chunk: `{"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`, plain: 1},
		{name: "usage", chunk: `{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":0,"total_tokens":9}}`, usage: true},
		{name: "zero usage", chunk: `{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}`},
		{name: "not json", chunk: `[DONE]`},
	} {
		plain, usage, fin := routedPlainTextChunk([]byte("data: " + tc.chunk + "\n\n"))
		if plain != tc.plain || usage != tc.usage || fin != tc.fin {
			t.Fatalf("%s: got plain=%d usage=%v finish=%v, want %d/%v/%v", tc.name, plain, usage, fin, tc.plain, tc.usage, tc.fin)
		}
	}
}

func TestRoutedDeliveredTextEarlyEndCompTokens(t *testing.T) {
	chunk := func(body string) []byte { return []byte("data: " + body + "\n\n") }
	content := func(text string) []byte {
		raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": text}}}})
		return chunk(string(raw))
	}
	usage := chunk(`{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":1}}`)
	finish := chunk(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)

	var none *routedDeliveredText
	if got := none.earlyEndCompTokens(7, 100); got != 7 {
		t.Fatalf("no tracker: got %d, want 7", got)
	}

	early := &routedDeliveredText{}
	early.observe(usage)
	early.observe(content(strings.Repeat("a", 300)))
	if got := early.earlyEndCompTokens(1, 1000); got != 76 {
		t.Fatalf("usage before the output: got %d, want 1+75", got)
	}
	if got := early.earlyEndCompTokens(1, 50); got != 50 {
		t.Fatalf("output bound: got %d, want 50", got)
	}
	if got := early.earlyEndCompTokens(60, 50); got != 60 {
		t.Fatalf("reported above the bound is not lowered here: got %d, want 60", got)
	}

	current := &routedDeliveredText{}
	current.observe(content(strings.Repeat("a", 300)))
	current.observe(usage)
	if got := current.earlyEndCompTokens(70, 1000); got != 70 {
		t.Fatalf("usage that covers the output: got %d, want 70", got)
	}
	current.observe(content("abcde"))
	if got := current.earlyEndCompTokens(70, 1000); got != 72 {
		t.Fatalf("text after the usage frame: got %d, want 70+2", got)
	}

	final := &routedDeliveredText{}
	final.observe(content(strings.Repeat("7", 300)))
	final.observe(finish)
	final.observe(usage)
	if got := final.earlyEndCompTokens(40, 1000); got != 40 {
		t.Fatalf("final usage: got %d, want 40", got)
	}
}

// A routed stream that reported usage and ends before its terminal marker
// bills the reported completion tokens plus an estimate of the text delivered
// after the latest usage frame. Final usage and completed streams bill the
// reported usage.
func TestRoutedStreamBillsDeliveredOutputWhenItEndsEarly(t *testing.T) {
	const marker = "ENDMARK"
	content := strings.Repeat("a", 300)
	// The write that fails may or may not have been counted as delivered.
	minAfter, maxAfter := int64(len(content)+3)/4, int64(len(content)+len(marker)+3)/4
	sse := func(v map[string]any) string {
		raw, _ := json.Marshal(v)
		return "data: " + string(raw) + "\n\n"
	}
	chunk := func(delta map[string]any, finish any, usage map[string]int) string {
		v := map[string]any{"id": "c1", "object": "chat.completion.chunk", "model": "m"}
		if delta != nil || finish != nil {
			if delta == nil {
				delta = map[string]any{}
			}
			v["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
		} else {
			v["choices"] = []any{}
		}
		if usage != nil {
			v["usage"] = usage
		}
		return sse(v)
	}
	usageOf := func(prompt, completion int) map[string]int {
		return map[string]int{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion}
	}
	usageFrame := func(prompt, completion int) string { return chunk(nil, nil, usageOf(prompt, completion)) }
	contentFrame := func(text string) string {
		return chunk(map[string]any{"role": "assistant", "content": text}, nil, nil)
	}
	// run streams upstreamBody; a non-empty stopAt loses the buyer connection
	// at the first write that contains it.
	run := func(t *testing.T, upstreamBody, stopAt string) routedBillingCloseRequest {
		t.Helper()
		h, _, key, _, getClosed := newUseBoundCloseTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, upstreamBody)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":131072,"messages":[{"role":"user","content":"stream"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		var w http.ResponseWriter = rec
		if stopAt != "" {
			w = &stopAtMarkerWriter{ResponseRecorder: rec, marker: stopAt}
		}
		h.ServeHTTP(w, req)
		closed := getClosed()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close, got %d", len(closed))
		}
		return closed[0]
	}
	wantDisconnect := func(t *testing.T, cl routedBillingCloseRequest, minComp, maxComp int64) {
		t.Helper()
		if cl.UseBound || cl.SettleReason != "client_disconnect_with_usage" || cl.PromptTokens != 9 {
			t.Fatalf("got %+v, want client_disconnect_with_usage at the reported prompt without use_bound", cl)
		}
		if cl.CompletionTokens < minComp || cl.CompletionTokens > maxComp {
			t.Fatalf("completion=%d, want %d..%d", cl.CompletionTokens, minComp, maxComp)
		}
	}

	t.Run("usage before the output then disconnect adds the delivered text", func(t *testing.T) {
		for _, reported := range []int{0, 1} {
			cl := run(t, usageFrame(9, reported)+contentFrame(content)+contentFrame(marker)+"data: [DONE]\n\n", marker)
			wantDisconnect(t, cl, int64(reported)+minAfter, int64(reported)+maxAfter)
		}
	})

	t.Run("usage on every chunk then disconnect bills the reported usage", func(t *testing.T) {
		body := chunk(map[string]any{"role": "assistant", "content": content}, nil, usageOf(9, 60)) +
			chunk(map[string]any{"content": content}, nil, usageOf(9, 120)) +
			contentFrame(marker) + "data: [DONE]\n\n"
		// Only the chunk whose write failed can come after the latest usage.
		wantDisconnect(t, run(t, body, marker), 120, 120+int64(len(marker)+3)/4)
	})

	t.Run("tool call deltas with usage on every chunk are not inflated", func(t *testing.T) {
		toolDelta := func(args string) map[string]any {
			return map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "function": map[string]any{"arguments": args},
			}}}
		}
		body := chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
			"index": 0, "id": "call_0123456789abcdef", "type": "function",
			"function": map[string]any{"name": "lookup", "arguments": ""},
		}}}, nil, usageOf(9, 1))
		for i := 2; i <= 20; i++ {
			body += chunk(toolDelta("ab"), nil, usageOf(9, i))
		}
		// Two more deltas after the latest usage, then the lost write.
		body += chunk(toolDelta("ab"), nil, nil) + chunk(toolDelta("ab"), nil, nil) + contentFrame(marker) + "data: [DONE]\n\n"
		// Each later delta carries 2 bytes of arguments.
		wantDisconnect(t, run(t, body, marker), 20+(2*2+3)/4, 20+int64(2*2+len(marker)+3)/4)
	})

	t.Run("digit heavy output with final usage then disconnect bills the reported usage", func(t *testing.T) {
		digits := strings.Repeat("0123456789abcdef ", 40)
		body := contentFrame(digits) + chunk(nil, "stop", nil) + usageFrame(9, 150) + "data: [DONE]\n\n"
		// The buyer is lost at the write of the final usage chunk.
		wantDisconnect(t, run(t, body, `"completion_tokens":150`), 150, 150)
	})

	t.Run("reported usage above the delivered text is kept", func(t *testing.T) {
		cl := run(t, contentFrame("hello")+usageFrame(9, 5000)+contentFrame(marker)+"data: [DONE]\n\n", marker)
		wantDisconnect(t, cl, 5000, 5000+int64(len(marker)+3)/4)
	})

	t.Run("usage before the output then upstream end without terminal marker adds the delivered text", func(t *testing.T) {
		cl := run(t, usageFrame(9, 1)+contentFrame(content), "")
		if cl.UseBound || (cl.SettleReason != "stream_truncated_with_usage" && cl.SettleReason != "stream_error_with_usage") || cl.PromptTokens != 9 {
			t.Fatalf("got %+v, want a with-usage early-end close at the reported prompt", cl)
		}
		if cl.CompletionTokens != 1+minAfter {
			t.Fatalf("completion=%d, want %d", cl.CompletionTokens, 1+minAfter)
		}
	})

	t.Run("completed stream bills its final usage", func(t *testing.T) {
		cl := run(t, contentFrame(content)+chunk(nil, "stop", nil)+usageFrame(9, 7)+"data: [DONE]\n\n", "")
		if cl.UseBound || cl.SettleReason != "completed" || cl.PromptTokens != 9 || cl.CompletionTokens != 7 {
			t.Fatalf("got %+v, want completed at the reported 9/7", cl)
		}
	})
}
