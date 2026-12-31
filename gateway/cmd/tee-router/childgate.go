package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/attestedupstream"
	"github.com/augstar/macprovider-gateway/internal/childgate"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

// The child-safety gate (SPEC-054 R038) for gated requests. Both settings
// are literals in the measured compose, never runtime values:
//   - TEE_ROUTER_CLASSIFIER_URL: the classifier container on the compose's
//     internal network. Unset: every gated request gets 503
//     safety_check_unavailable.
//   - TEE_ROUTER_GATE_PROVISIONAL=1: staging only (the production and
//     standby compose checks refuse it). While childgate.Provisional is
//     true, a build without it answers every gated request 503.
const (
	envClassifierURL   = "TEE_ROUTER_CLASSIFIER_URL"
	envGateProvisional = "TEE_ROUTER_GATE_PROVISIONAL"

	gateCountersPath = "/internal/childgate/hourly"

	// Hop trailers on a gated stream, for the gateway only: how the stream
	// ended, and whether any checked text was released to the client.
	headerGatedOutcome  = gatedkey.OutcomeTrailer
	headerGatedReleased = gatedkey.ReleasedTrailer

	gatedOutcomeOK          = gatedkey.OutcomeOK
	gatedOutcomeCut         = gatedkey.OutcomeCut
	gatedOutcomeUnavailable = gatedkey.OutcomeUnavailable
	gatedOutcomeStreamError = gatedkey.OutcomeStreamError
)

// newChildGate builds the gate from the two compose literals.
func newChildGate(classifierURL string, provisional bool) (*childgate.Gate, error) {
	counters := childgate.NewCounters(nil)
	classifierURL = strings.TrimSpace(classifierURL)
	if classifierURL == "" {
		return childgate.New(nil, provisional, counters), nil
	}
	u, err := url.Parse(classifierURL)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.User != nil {
		return nil, fmt.Errorf("invalid %s %q: want http://host:port on the compose's internal network", envClassifierURL, classifierURL)
	}
	hc := &http.Client{
		Timeout: childgate.ClassifierTimeout + time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			MaxIdleConnsPerHost: childgate.QueueCap,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return childgate.New(childgate.NewLlamaGuard(classifierURL, hc), provisional, counters), nil
}

// gateMessages reads the turns of a gated chat body (already checked by
// gatedkey.BodyRefusal: plain text messages only).
func gateMessages(body []byte) ([]childgate.Message, bool) {
	var obj struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, false
	}
	out := make([]childgate.Message, len(obj.Messages))
	for i, m := range obj.Messages {
		out[i] = childgate.Message{Role: m.Role, Content: m.Content}
	}
	return out, true
}

// gateRefusal maps a request outcome to the response. ok is true on Allow.
func gateRefusal(o childgate.Outcome) (status int, code, msg string) {
	switch o {
	case childgate.Allow:
		return 0, "", ""
	case childgate.BlockFloor, childgate.BlockClassifier:
		return http.StatusBadRequest, gatedkey.CodeContentPolicy, childgate.ContentPolicyMessage
	case childgate.TooLong:
		return http.StatusBadRequest, gatedkey.CodeContextTooLong, childgate.TooLongMessage
	case childgate.Unsupported:
		return http.StatusBadRequest, gatedkey.CodeUnsupportedLanguage, childgate.UnsupportedLanguageMessage
	default:
		return http.StatusServiceUnavailable, gatedkey.CodeSafetyUnavailable, childgate.UnavailableMessage
	}
}

// stopEvent is the event that ends a cut reply inside the sealed stream.
func stopEvent(o childgate.Outcome) []byte {
	_, code, msg := gateRefusal(o)
	typ := "invalid_request_error"
	if code == gatedkey.CodeSafetyUnavailable {
		typ = "api_error"
	}
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"type": typ, "code": code, "message": msg}})
	return append(append([]byte("data: "), b...), '\n', '\n')
}

// wantContinuousUsage reports whether the upstream is known to honour
// stream_options.continuous_usage_stats: the attested upstream (checked
// against the production supplier and model) or a loopback vLLM-compatible
// engine. Other engines may refuse the field.
func wantContinuousUsage(attested bool, enclaveCache string, loopbackUpstream bool) bool {
	return attested || (enclaveCache == enclaveCacheVLLMSalt && loopbackUpstream)
}

// withRunningUsage asks the upstream for usage, whatever the client sent.
// continuousUsage also asks for usage on every chunk, so a cut can bill what
// was received; without it a cut bills the bytes received.
func withRunningUsage(prepared []byte, continuousUsage bool) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(prepared, &obj); err != nil {
		return nil, err
	}
	obj["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	if continuousUsage {
		obj["stream_options"] = json.RawMessage(`{"include_usage":true,"continuous_usage_stats":true}`)
	}
	return json.Marshal(obj)
}

// gatedWriter serialises writes to the sealed stream and sends keep-alives
// while text is held.
type gatedWriter struct {
	mu       sync.Mutex
	ew       *ehbp.DerivedResponseWriter
	last     time.Time
	err      error
	done     chan struct{}
	stopOnce sync.Once
}

func newGatedWriter(ew *ehbp.DerivedResponseWriter) *gatedWriter {
	gw := &gatedWriter{ew: ew, last: time.Now(), done: make(chan struct{})}
	go gw.keepAlive()
	return gw
}

// keepAliveEvent is a fixed-size SSE comment.
var keepAliveEvent = func() []byte {
	b := make([]byte, childgate.KeepAlivePadBytes)
	copy(b, ": keep-alive")
	for i := len(": keep-alive"); i < len(b)-2; i++ {
		b[i] = ' '
	}
	b[len(b)-2], b[len(b)-1] = '\n', '\n'
	return b
}()

func (gw *gatedWriter) keepAlive() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-gw.done:
			return
		case now := <-t.C:
			gw.mu.Lock()
			if gw.err == nil && now.Sub(gw.last) >= childgate.KeepAliveInterval {
				if _, err := gw.ew.Write(keepAliveEvent); err != nil {
					gw.err = err
				} else {
					gw.ew.Flush()
					gw.last = now
				}
			}
			gw.mu.Unlock()
		}
	}
}

func (gw *gatedWriter) write(event []byte) error {
	padded := padSSEBucket(event)
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.err != nil {
		return gw.err
	}
	_, err := gw.ew.Write(padded)
	clear(padded)
	if err != nil {
		gw.err = err
		return err
	}
	gw.ew.Flush()
	gw.last = time.Now()
	return nil
}

// stop ends the keep-alives; no write happens after it returns.
func (gw *gatedWriter) stop() {
	gw.stopOnce.Do(func() { close(gw.done) })
	gw.mu.Lock()
	gw.err = io.ErrClosedPipe
	gw.mu.Unlock()
}

// gatedUsage counts what was received from upstream: the last running
// usage, plus one token per UTF-8 byte of text received after it.
// promptBytes is the UTF-8 size of the request's message text: with no
// running usage from upstream, the prompt is counted as one token per byte
// (the gateway caps it at its own prompt bound), so a cut never bills a
// prompt at zero.
type gatedUsage struct {
	prompt, completion, cached int64
	sawUsage                   bool
	bytesSince                 int64
	promptBytes                int64
}

func (u gatedUsage) counts() usageCounts {
	prompt := u.prompt
	if !u.sawUsage {
		prompt = u.promptBytes
	}
	return usageCounts{Prompt: prompt, Completion: u.completion + u.bytesSince, CachedPrompt: min(u.cached, prompt), SawUsage: true}
}

// gatedFinishReasons are the finish reasons passed on; any other becomes
// "stop", so no upstream value reaches the client unchecked.
var gatedFinishReasons = map[string]bool{"stop": true, "length": true, "content_filter": true}

func newGatedChunkID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "chatcmpl-" + hex.EncodeToString(b[:])
}

type gatedChunk struct {
	Choices []json.RawMessage `json:"choices"`
	Usage   json.RawMessage   `json:"usage"`
}

type gatedChoice struct {
	Delta        map[string]json.RawMessage `json:"delta"`
	FinishReason json.RawMessage            `json:"finish_reason"`
}

// textField reads a delta text field: a string, null or absent. ok is
// false for any other type.
func textField(d map[string]json.RawMessage, k string) (string, bool) {
	raw, present := d[k]
	if !present {
		return "", true
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", true
	}
	if raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// errMalformedUpstreamChunk ends a gated stream whose upstream sent a chunk
// that is not a well-formed chat completion chunk.
var errMalformedUpstreamChunk = errors.New("malformed upstream chunk")

// gatedStreamEnd says how a gated stream ended: stop is the outcome that cut
// it (Allow when it was not cut), released whether any checked text reached
// the client.
type gatedStreamEnd struct {
	stop     childgate.Outcome
	released bool
}

// outcome is the X-Malibu-Gated-Outcome value for a stream that ended with
// err.
func (e gatedStreamEnd) outcome(err error) string {
	switch {
	case err != nil:
		return gatedOutcomeStreamError
	case e.stop == childgate.Allow:
		return gatedOutcomeOK
	case e.stop == childgate.Unavailable:
		return gatedOutcomeUnavailable
	default:
		return gatedOutcomeCut
	}
}

// streamGatedSSE relays a gated stream: nothing the upstream sends reaches
// the client unchanged. Text is held window by window and released, in
// upstream order, as chunks tee-router builds, only after the gate passes
// it. On a stop it cancels the upstream and ends the stream with the stop
// event. end.stop reports a cut; err a failed stream (no clean end): a
// transport failure, an event over the size cap or a malformed chunk.
func streamGatedSSE(ctx context.Context, body io.Reader, gw *gatedWriter, reply *childgate.Reply, cancel context.CancelFunc, model string, promptBytes int64) (usage gatedUsage, end gatedStreamEnd, err error) {
	usage.promptBytes = promptBytes
	reader := newTEEStreamLineReader(body, maxSSELineBytes)
	defer reader.Clear()
	defer reply.Clear()
	var (
		id           = newGatedChunkID()
		created      = time.Now().Unix()
		finish       string
		sentRole     bool
		dataLines    []string
		dataBytes    int
		sawDone      bool
		firstLine    = true
		pendingStops = childgate.Allow
	)
	emit := func(pieces []childgate.Piece) error {
		for _, p := range pieces {
			delta := map[string]string{}
			if !sentRole {
				delta["role"] = "assistant"
				sentRole = true
			}
			if p.Kind == childgate.KindReasoning {
				delta["reasoning_content"] = p.Text
			} else {
				delta["content"] = p.Text
			}
			if err := gw.write(buildChunk(id, created, model, delta, nil)); err != nil {
				return err
			}
			end.released = true
		}
		return nil
	}
	dropData := func() {
		clear(dataLines)
		dataLines = dataLines[:0]
		dataBytes = 0
	}
	defer dropData()
	stop := func(o childgate.Outcome) (gatedUsage, gatedStreamEnd, error) {
		cancel()
		end.stop = o
		if werr := gw.write(stopEvent(o)); werr != nil {
			return usage, end, werr
		}
		if werr := gw.write([]byte("data: [DONE]\n\n")); werr != nil {
			return usage, end, werr
		}
		return usage, end, nil
	}
	handle := func(payload string) (childgate.Outcome, error) {
		raw := []byte(payload)
		// A malformed chunk ends the stream as an upstream error; its bytes
		// are not text and are not billed.
		refuse := func() (childgate.Outcome, error) {
			return childgate.Allow, errMalformedUpstreamChunk
		}
		if gatedkey.HasDuplicateKeys(raw) {
			return refuse()
		}
		var ch gatedChunk
		if json.Unmarshal(raw, &ch) != nil {
			return refuse()
		}
		var texts []childgate.Piece
		for _, rawChoice := range ch.Choices {
			var c gatedChoice
			if json.Unmarshal(rawChoice, &c) != nil {
				return refuse()
			}
			rc, ok1 := textField(c.Delta, "reasoning_content")
			r2, ok2 := textField(c.Delta, "reasoning")
			ct, ok3 := textField(c.Delta, "content")
			if !ok1 || !ok2 || !ok3 {
				return refuse()
			}
			if r2 == rc {
				r2 = ""
			}
			for _, t := range []childgate.Piece{{Kind: childgate.KindReasoning, Text: rc}, {Kind: childgate.KindReasoning, Text: r2}, {Kind: childgate.KindAnswer, Text: ct}} {
				if t.Text != "" {
					texts = append(texts, t)
				}
			}
			if fr := bytes.TrimSpace(c.FinishReason); len(fr) > 0 && !bytes.Equal(fr, []byte("null")) {
				var v string
				if json.Unmarshal(fr, &v) != nil || !gatedFinishReasons[v] {
					v = "stop"
				}
				finish = v
			}
		}
		if u := extractUsageFromJSON(raw); u.SawUsage {
			usage.prompt = max(usage.prompt, u.Prompt)
			usage.completion = max(usage.completion, u.Completion)
			usage.cached = max(usage.cached, u.CachedPrompt)
			usage.sawUsage = true
			usage.bytesSince = 0
		} else {
			for _, t := range texts {
				usage.bytesSince += int64(len(t.Text))
			}
		}
		for _, t := range texts {
			pieces, err := reply.Add(ctx, t.Kind, t.Text)
			if o, isStop := childgate.IsStop(err); isStop {
				return o, nil
			}
			if err := emit(pieces); err != nil {
				return childgate.Allow, err
			}
		}
		return childgate.Allow, nil
	}
	for {
		line, ok, readErr := reader.ReadLine()
		if readErr != nil {
			return usage, end, readErr
		}
		if !ok {
			break
		}
		if firstLine {
			line = strings.TrimPrefix(line, "\ufeff")
			firstLine = false
		}
		if rest, isData := strings.CutPrefix(line, "data:"); isData {
			rest = strings.TrimSpace(rest)
			// One event's data lines are capped together at the line cap.
			if dataBytes += len(rest) + 1; dataBytes > maxSSELineBytes {
				dropData()
				return usage, end, bufio.ErrTooLong
			}
			dataLines = append(dataLines, rest)
			continue
		}
		if line != "" {
			continue // comments, event names and ids are not passed on
		}
		if len(dataLines) == 0 {
			continue
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dropData()
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			sawDone = true
			break
		}
		o, werr := handle(payload)
		if werr != nil {
			return usage, end, werr
		}
		if o != childgate.Allow {
			pendingStops = o
			break
		}
	}
	if pendingStops == childgate.Allow && len(dataLines) > 0 {
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		if payload == "[DONE]" {
			sawDone = true
		} else if payload != "" {
			o, werr := handle(payload)
			if werr != nil {
				return usage, end, werr
			}
			pendingStops = o
		}
	}
	if pendingStops != childgate.Allow {
		return stop(pendingStops)
	}
	pieces, ferr := reply.Finish(ctx)
	if o, isStop := childgate.IsStop(ferr); isStop {
		return stop(o)
	}
	if err := emit(pieces); err != nil {
		return usage, end, err
	}
	if finish == "" && !sawDone {
		// The upstream ended without finishing: no clean end.
		return usage, end, io.ErrUnexpectedEOF
	}
	if finish == "" {
		finish = "stop"
	}
	if err := gw.write(buildChunk(id, created, model, map[string]string{}, &finish)); err != nil {
		return usage, end, err
	}
	if err := gw.write([]byte("data: [DONE]\n\n")); err != nil {
		return usage, end, err
	}
	return usage, end, nil
}

// buildChunk returns one released chat.completion.chunk event.
func buildChunk(id string, created int64, model string, delta map[string]string, finish *string) []byte {
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	b, _ := json.Marshal(chunk)
	return append(append([]byte("data: "), b...), '\n', '\n')
}

// relayGatedSSE writes a gated stream to the client and sets the usage
// trailers for everything received from upstream, on a normal end, on a
// cut and on a failed stream that received something. A failed stream that
// received nothing sets no usage trailers, so the gateway takes its
// stream-error path. The outcome trailers say how the stream ended and
// whether any checked text was released.
func (tr *teeRouter) relayGatedSSE(w http.ResponseWriter, ew *ehbp.DerivedResponseWriter, upResp *http.Response, reply *childgate.Reply, cancel context.CancelFunc, ctx context.Context, model string, promptBytes int64) {
	gw := newGatedWriter(ew)
	defer gw.stop()
	usage, end, err := streamGatedSSE(ctx, upResp.Body, gw, reply, cancel, model, promptBytes)
	gw.stop()
	if err != nil {
		// No EOF sentinel, so the client sees the stream as broken, but
		// what was received is still reported: a failed stream is never
		// billed below what upstream generated.
		cancel()
		tr.logger.Warn("tee-router gated SSE stream failed; omitting EOF sentinel", "err", err)
	} else {
		_ = ew.Finish()
	}
	if err == nil || usage.sawUsage || usage.bytesSince > 0 {
		c := usage.counts()
		w.Header().Set(headerUsagePromptTokens, strconv.FormatInt(c.Prompt, 10))
		w.Header().Set(headerUsageCompletionTok, strconv.FormatInt(c.Completion, 10))
		w.Header().Set(headerUsageCachedPrompt, strconv.FormatInt(c.CachedPrompt, 10))
	}
	w.Header().Set(headerGatedOutcome, end.outcome(err))
	released := "0"
	if end.released {
		released = "1"
	}
	w.Header().Set(headerGatedReleased, released)
}

// handleGateCounters returns the gate's closed-hour totals (counts under 5
// as "<5"), for the operator-authenticated admin view behind the gateway.
func (tr *teeRouter) handleGateCounters(w http.ResponseWriter, r *http.Request) {
	if !tr.authorizeInbound(r) {
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Missing or invalid inbound bearer token")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"hours": tr.gate.Counters().Closed()})
}

// gatedUpstreamErrorBody is the only error body a gated client gets for an
// upstream error: no upstream byte reaches a gated key unchecked.
const gatedUpstreamErrorBody = `{"error":{"message":"The model service returned an error. Try again shortly.","type":"api_error","code":"upstream_error"}}`

// relayGatedResponse writes the response to a gated request. Gated
// requests are sealed and streamed (gatedRequestRefusal), so a success is
// always an SSE stream held back by the gate; an upstream error is relayed
// with its status and a fixed body tee-router writes, never the upstream's.
func (tr *teeRouter) relayGatedResponse(w http.ResponseWriter, ctx context.Context, upResp *http.Response, evidence *attestedupstream.Evidence, id *ehbp.Identity, respCtx *ehbp.ResponseContext, reply *childgate.Reply, cancel context.CancelFunc, expectedModel string, promptBytes int64) {
	if upResp.StatusCode != http.StatusOK {
		// Any status but 200 gets the fixed error; one below 400 (a
		// redirect, an empty or partial success) is answered as 502.
		reply.Clear()
		_, _ = io.Copy(io.Discard, io.LimitReader(upResp.Body, defaultMaxErrorRespBytes))
		fixed := *upResp
		if fixed.StatusCode < 400 {
			fixed.StatusCode = http.StatusBadGateway
			fixed.Status = ""
		}
		fixed.Header = http.Header{"Content-Type": []string{"application/json"}}
		if ra := upResp.Header.Get("Retry-After"); ra != "" {
			if _, err := strconv.Atoi(ra); err == nil {
				// relayInferenceResponse writes only Content-Type from
				// the response headers, so the value goes on w directly.
				w.Header().Set("Retry-After", ra)
			}
		}
		fixed.Body = io.NopCloser(strings.NewReader(gatedUpstreamErrorBody))
		fixed.ContentLength = int64(len(gatedUpstreamErrorBody))
		tr.relayInferenceResponse(w, &fixed, evidence, id, respCtx, true, true, expectedModel)
		return
	}
	if fp, fpErr := id.KeyFingerprint(); fpErr == nil {
		w.Header().Set(headerEHBPKeyID, fp)
	}
	respBoundary := "proxy"
	if rd, rdErr := ehbp.ReportDataWithConfinement(id, tr.confinementHash); rdErr == nil {
		respBoundary = tr.effectiveBoundary(hex.EncodeToString(rd[:]))
	}
	w.Header().Set(headerEHBPBoundary, respBoundary)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Add("Trailer", headerUsagePromptTokens)
	w.Header().Add("Trailer", headerUsageCompletionTok)
	w.Header().Add("Trailer", headerUsageCachedPrompt)
	w.Header().Add("Trailer", headerGatedOutcome)
	w.Header().Add("Trailer", headerGatedReleased)
	w.Header().Set("Cache-Control", "no-store")
	ew, err := id.SetupDerivedResponseEncryption(w, respCtx)
	if err != nil {
		reply.Clear()
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_encrypt_failed", "Failed to setup encrypted response")
		return
	}
	ew.WriteHeader(upResp.StatusCode)
	if err := writeEvidenceSSEPreamble(ew, evidence); err != nil {
		reply.Clear()
		tr.logger.Warn("tee-router: evidence preamble write failed; omitting EOF sentinel", "err", err)
		return
	}
	model := strings.TrimSpace(expectedModel)
	tr.relayGatedSSE(w, ew, upResp, reply, cancel, ctx, model, promptBytes)
}
