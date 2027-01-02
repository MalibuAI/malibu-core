package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-ehbp"
)

type anthropicMessagesAdapterContextKey struct{}

type anthropicMessagesTranslationError struct {
	typ     string
	code    string
	message string
	// param names the refused field for logs; the Anthropic error shape has none.
	param string
}

func (e anthropicMessagesTranslationError) Error() string { return e.message }

type anthropicMessagesAdapter struct {
	dst                 http.ResponseWriter
	requestID           string
	now                 func() time.Time
	runtimePolicy       *RuntimePolicy
	modelSupportsVision func(candidates []string, hasTools bool) bool

	model                   string
	stream                  bool
	hasTools                bool
	hasToolResultImages     bool
	includeToolImages       bool
	guaranteedToolSelection bool
	// promptCacheKey is metadata.user_id, which partitions the auto-prefix
	// conversation key like an OpenAI prompt_cache_key (#2365). Agents such as
	// Claude Code send one per session; an app that sends one per end user
	// gets one partition per user. It is never forwarded.
	promptCacheKey string

	status      int
	wroteHeader bool
	earlySSE    bool
	wroteBody   bool
	body        bytes.Buffer
	lineBuf     bytes.Buffer
	prepared    []byte

	messageID          string
	contentIndex       int
	textOpen           bool
	toolCalls          map[int]*anthropicStreamToolCall
	toolOrder          []int
	finishReason       string
	streamUsage        *anthropicUsage
	startUsage         anthropicUsage
	streamDone         bool
	streamInvalid      *anthropicMessagesTranslationError
	streamOutcome      string
	terminalStopReason string
	stopSequence       *string
	stopSequences      []string
	maxStopSequenceLen int
	streamTextTail     string
	streamRefusal      bool
	finished           bool
	replayBody         bool
	writeErr           error
	dedupeCapture      []byte
	poisoned           bool
	streamThinkFilter
	// thinkingRequested: the request enabled `thinking`, so provider
	// reasoning_content is returned as thinking blocks (else dropped).
	thinkingRequested       bool
	adaptiveEffortDefaulted bool
	// thinkingAdaptive is true when the request sent thinking.type=adaptive,
	// with or without output_config.effort. Claude Code always sends adaptive
	// thinking plus an explicit effort, so a model-id alias suffix must still
	// win over that effort instead of returning a conflict.
	thinkingAdaptive    bool
	thinkingOpen        bool
	thinkingSignature   string
	emittedContentBlock bool
	// structuredThinkingAllowed: signatures and redacted/encrypted reasoning
	// may be surfaced. Off by default (fleet/coordinator providers); set only
	// by the routed lane when the serving upstream is a Claude model.
	structuredThinkingAllowed bool
	// nativeHints is read by hedge legs and cleared when a committed
	// stream releases the request body (it copies system and message blocks).
	nativeHints atomic.Pointer[anthropicNativeHints]
	// errorParam preserves the param field from gateway-authored translation
	// errors when the adapter re-emits the buffered error envelope.
	errorParam string
}

// anthropicNativeHints captures Anthropic-native request metadata (cache_control
// breakpoints and assistant thinking/redacted_thinking blocks with signatures)
// so routed Claude upstreams can preserve them while OpenAI-compatible upstreams
// receive a strictly allowlisted chat payload with no unknown fields.
type anthropicNativeHints struct {
	systemBlocks []map[string]any
	// msgCacheControls maps translated chat message index -> content block cache_control
	// (either a single block cache_control or per-block text parts).
	msgCacheControls map[int]anthropicMessageCacheHint
	// assistantThinkingBlocks maps translated chat message index -> original
	// thinking / redacted_thinking blocks (preserving signatures and opaque data).
	assistantThinkingBlocks map[int][]map[string]any
}

// carriesCacheControl reports whether any hinted block carries a buyer
// cache_control breakpoint (thinking blocks included).
func (h *anthropicNativeHints) carriesCacheControl() bool {
	if h == nil {
		return false
	}
	if anthropicBlocksCarryCacheControl(h.systemBlocks) {
		return true
	}
	for _, hint := range h.msgCacheControls {
		if anthropicBlocksCarryCacheControl(hint.blocks) {
			return true
		}
	}
	for _, tb := range h.assistantThinkingBlocks {
		if anthropicBlocksCarryCacheControl(tb) {
			return true
		}
	}
	return false
}

// keptBytes is what the adapter keeps of the client request besides its
// cache hints (anthropicNativeHints.heldBytes), costed like
// decodedJSONBytes; the request body hold charges it (chat_proxy.go).
func (a *anthropicMessagesAdapter) keptBytes() int64 {
	n := int64(len(a.model) + len(a.promptCacheKey))
	for _, s := range a.stopSequences {
		n += decodedJSONValueBytes + int64(len(s))
	}
	return n
}

// heldBytes is what the hints keep, costed like decodedJSONBytes: the
// bytes of their keys and strings plus decodedJSONValueBytes per value.
// The request body hold charges it for as long as the hints live.
func (h *anthropicNativeHints) heldBytes() int64 {
	if h == nil {
		return 0
	}
	n := decodedBlocksBytes(h.systemBlocks)
	for _, hint := range h.msgCacheControls {
		n += decodedJSONValueBytes + decodedBlocksBytes(hint.blocks)
	}
	for _, tb := range h.assistantThinkingBlocks {
		n += decodedJSONValueBytes + decodedBlocksBytes(tb)
	}
	return n
}

func decodedBlocksBytes(blocks []map[string]any) int64 {
	n := int64(decodedJSONValueBytes)
	for _, b := range blocks {
		n += decodedValueBytes(b)
	}
	return n
}

func decodedValueBytes(v any) int64 {
	n := int64(decodedJSONValueBytes)
	switch x := v.(type) {
	case string:
		n += int64(len(x))
	case map[string]any:
		for k, e := range x {
			n += int64(len(k)) + decodedValueBytes(e)
		}
	case []any:
		for _, e := range x {
			n += decodedValueBytes(e)
		}
	case []map[string]any:
		n += decodedBlocksBytes(x)
	}
	return n
}

type anthropicMessageCacheHint struct {
	// blocks holds structured text blocks with optional cache_control when a
	// user/tool message had cache_control on one or more blocks.
	blocks []map[string]any
}

var anthropicKnownTopLevelKeys = []string{"model", "models", "max_tokens", "system", "messages", "tools", "tool_choice", "stream", "stop_sequences", "temperature", "top_p", "top_k", "metadata", "service_tier", "thinking", "output_config", "output_format", "provider"}

// anthropicThinkingToReasoningEffort maps Messages `thinking` to the chat
// `reasoning_effort` the provider passes to the chat template (SPEC-018
// §3.12). Enabled and adaptive thinking never send `low`: GLM-5.3 renders
// `low` as "Reasoning Effort: Low" and then skips reasoning, and the provider
// substitutes `low` for an omitted effort when tools are declared. `medium`
// is each catalog reasoning template's default level (GLM-5.3 and DeepSeek-V4
// fall back to their defaults for it), so enabled budgets below 16384 tokens
// and adaptive send `medium`; larger budgets send `high`. Disabled is `none`:
// an explicit `low` turns thinking on for a template with a thinking switch
// (SPEC-018 v0.3.16), and `none` renders the lowest level where a model
// cannot disable reasoning.
func anthropicThinkingToReasoningEffort(raw json.RawMessage) (bool, string, error) {
	if len(bytes.TrimSpace(raw)) == 0 || anthropicRawIsNull(raw) {
		return false, "", nil
	}
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawObj); err != nil || rawObj == nil {
		return false, "", fmt.Errorf("thinking must be an object")
	}
	for k, v := range rawObj {
		if k != "type" && k != "budget_tokens" && k != "display" {
			return false, "", fmt.Errorf("thinking.%s is not supported", k)
		}
		if k == "display" && len(bytes.TrimSpace(v)) > 0 && !anthropicRawIsNull(v) {
			var s string
			if json.Unmarshal(v, &s) != nil {
				return false, "", fmt.Errorf("thinking.display must be a string")
			}
		}
	}
	var thinking struct {
		Type         string `json:"type"`
		BudgetTokens *int64 `json:"budget_tokens"`
	}
	if err := json.Unmarshal(raw, &thinking); err != nil {
		return false, "", fmt.Errorf("thinking must be an object")
	}
	if thinking.BudgetTokens != nil && *thinking.BudgetTokens < 0 {
		return false, "", fmt.Errorf("thinking.budget_tokens must be non-negative")
	}
	switch thinking.Type {
	case "enabled":
		if thinking.BudgetTokens != nil && *thinking.BudgetTokens >= chatReasoningHighBudgetThreshold {
			return true, "high", nil
		}
		return true, "medium", nil
	case "disabled":
		if _, hasBudget := rawObj["budget_tokens"]; hasBudget && !anthropicRawIsNull(rawObj["budget_tokens"]) {
			return false, "", fmt.Errorf("thinking.budget_tokens cannot be set when thinking is disabled")
		}
		return false, "none", nil
	case "adaptive":
		return true, "medium", nil
	default:
		return false, "", fmt.Errorf("thinking.type must be enabled, disabled or adaptive")
	}
}

type anthropicStreamToolCall struct {
	ID              string
	Name            string
	Opened          bool
	Closed          bool
	Index           int
	PendingArgument string
	Arguments       string
	ProviderID      bool
}

type anthropicUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

// anthropicUsageFromChat maps chat usage to the Anthropic shape, where
// input_tokens excludes prompt tokens read from or written to cache and
// cache_read_input_tokens / cache_creation_input_tokens report them (#2365, #155).
func anthropicUsageFromChat(u tokenUsage) anthropicUsage {
	cached := u.observedCachedTokens()
	if cached < 0 || cached > u.PromptTokens {
		// Out of range is reported as no cache read, as sanitizedCachedPromptTokens
		// does for /v1/chat/completions.
		cached = 0
	}
	created := u.observedCacheCreationTokens()
	if created < 0 || created > u.PromptTokens-cached {
		created = 0
	}
	return anthropicUsage{
		InputTokens:              u.PromptTokens - cached - created,
		CacheCreationInputTokens: created,
		CacheReadInputTokens:     cached,
		OutputTokens:             u.CompletionTokens,
	}
}

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("X-Demo-Token")) != "" {
		setNoStoreHeaders(w.Header())
		w.Header().Add("Vary", "Authorization")
		w.Header().Add("Vary", "X-Api-Key")
		w.Header().Add("Vary", "X-Demo-Token")
		writeAnthropicMessagesError(w, http.StatusUnauthorized, "authentication_error", "invalid_demo_token", "X-Demo-Token is not supported for /v1/messages")
		return
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+key)
		}
	}
	if len(r.Header.Values(ehbp.EncapsulatedKeyHeader)) > 0 {
		ew := newEHBPAnthropicErrorWriter(w)
		s.handleChatCompletions(ew, r.WithContext(withEHBPEndpointFamily(r.Context(), "messages")))
		ew.finish()
		return
	}
	adapter := newAnthropicMessagesAdapter(w, requestID(r), s.now)
	ctx := context.WithValue(r.Context(), anthropicMessagesAdapterContextKey{}, adapter)
	s.handleChatCompletions(adapter, r.WithContext(ctx))
	if r.Context().Err() != nil && adapter.status == 0 && adapter.body.Len() == 0 {
		return
	}
	adapter.finish()
}

func newAnthropicMessagesAdapter(dst http.ResponseWriter, requestID string, now func() time.Time) *anthropicMessagesAdapter {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &anthropicMessagesAdapter{
		dst:       dst,
		requestID: requestID,
		now:       now,
		toolCalls: make(map[int]*anthropicStreamToolCall),
	}
}

// appendThinkingSignature accumulates a streamed signature. A chunk that
// repeats the whole signature so far (or extends it) replaces it instead of
// being appended, so a provider that resends the full value cannot produce a
// corrupt concatenation.
func (a *anthropicMessagesAdapter) appendThinkingSignature(sig string) {
	if len(a.thinkingSignature) >= 16 && len(sig) >= len(a.thinkingSignature) && strings.HasPrefix(sig, a.thinkingSignature) {
		a.thinkingSignature = sig
		return
	}
	a.thinkingSignature += sig
}

func anthropicMessagesAdapterFromContext(ctx context.Context) *anthropicMessagesAdapter {
	adapter, _ := ctx.Value(anthropicMessagesAdapterContextKey{}).(*anthropicMessagesAdapter)
	return adapter
}

func writeAnthropicMessagesError(w http.ResponseWriter, status int, typ, code, message string, retryableOverride ...bool) {
	writeAnthropicMessagesErrorWithParam(w, status, typ, code, message, "", retryableOverride...)
}

func writeAnthropicMessagesErrorWithParam(w http.ResponseWriter, status int, typ, code, message, param string, retryableOverride ...bool) {
	if typ == "" {
		typ = "invalid_request_error"
	}
	if code == "" {
		code = "invalid_request"
	}
	retryable := gatewayRetryable(code)
	if len(retryableOverride) > 0 {
		retryable = retryableOverride[0]
	}
	setGatewayRetryAfter(w, status, code, retryable)
	errBody := map[string]any{
		"type":      typ,
		"message":   message,
		"code":      code,
		"retryable": retryable,
	}
	if param != "" {
		errBody["param"] = param
	}
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": errBody,
	})
}

func (a *anthropicMessagesAdapter) Header() http.Header {
	return a.dst.Header()
}

func (a *anthropicMessagesAdapter) WriteHeader(code int) {
	if a.earlySSE && a.stream && code == http.StatusOK {
		a.earlySSE = false
		a.emitSSE("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            a.effectiveMessageID(),
				"type":          "message",
				"role":          "assistant",
				"content":       []any{},
				"model":         a.model,
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         a.startUsage,
			},
		})
		a.flush()
		return
	}
	if a.wroteHeader {
		return
	}
	a.status = code
	a.wroteHeader = true
	if a.replayBody {
		a.dst.WriteHeader(code)
		return
	}
	if a.stream && code == http.StatusOK {
		h := a.dst.Header()
		h.Del("Content-Length")
		h.Set("Content-Type", "text/event-stream; charset=utf-8")
		h.Set("Cache-Control", "no-store, no-cache, no-transform")
		h.Set("X-Accel-Buffering", "no")
		a.dst.WriteHeader(code)
		a.emitSSE("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            a.effectiveMessageID(),
				"type":          "message",
				"role":          "assistant",
				"content":       []any{},
				"model":         a.model,
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         a.startUsage,
			},
		})
		a.flush()
	}
}

func (a *anthropicMessagesAdapter) Write(p []byte) (int, error) {
	if !a.wroteHeader {
		a.WriteHeader(http.StatusOK)
	}
	if a.replayBody {
		return a.dst.Write(p)
	}
	if a.status != http.StatusOK {
		_, _ = a.body.Write(p)
		if !a.stream && openAIErrorCode(a.body.Bytes()) == toolCallsDroppedCode {
			// A billed reply is written now, inside the handler, so the
			// id-less dedupe captures it and replays it (SPEC-018 §3.1.1).
			a.writeBufferedAnthropicError(a.status)
			return len(p), a.writeErr
		}
		return len(p), nil
	}
	if !a.stream {
		body := a.prepared
		if body == nil {
			body = p
		}
		a.dst.Header().Set("Content-Type", "application/json")
		a.writeBytes(body)
		a.wroteBody = true
		return len(p), a.writeErr
	}
	a.lineBuf.Write(p)
	for {
		line, err := a.lineBuf.ReadString('\n')
		if err != nil {
			a.lineBuf.WriteString(line)
			return len(p), a.writeErr
		}
		a.handleChatStreamLine(line)
		if a.writeErr != nil {
			return 0, a.writeErr
		}
	}
}

// writeSSEComment writes a valid Anthropic SSE ping keepalive to a live stream.
func (a *anthropicMessagesAdapter) writeSSEComment(_ []byte) error {
	if !a.stream || a.replayBody || a.status != http.StatusOK || a.streamDone || a.earlySSE {
		return nil
	}
	a.emitSSE("ping", map[string]any{"type": "ping"})
	return a.writeErr
}

// startEarlySSEKeepalive flushes HTTP 200 OK with text/event-stream and a raw
// SSE comment keepalive before message_start (never event: ping before
// message_start).
func (a *anthropicMessagesAdapter) startEarlySSEKeepalive() error {
	if !a.stream || a.replayBody || a.wroteHeader {
		return nil
	}
	a.status = http.StatusOK
	a.wroteHeader = true
	a.earlySSE = true
	h := a.dst.Header()
	h.Del("Content-Length")
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store, no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	h.Set(unlimitedPriorityHeader, unlimitedLaneSlow)
	a.dst.WriteHeader(http.StatusOK)
	a.writeBytes([]byte(": keepalive\n\n"))
	a.flush()
	return a.writeErr
}

// writeRawSSEKeepalive emits a raw SSE comment keepalive during an early hold
// before message_start.
func (a *anthropicMessagesAdapter) writeRawSSEKeepalive() error {
	if !a.stream || a.replayBody || !a.earlySSE || a.streamDone {
		return nil
	}
	a.writeBytes([]byte(": keepalive\n\n"))
	a.flush()
	return a.writeErr
}

// writeEarlySSEError emits a valid Anthropic SSE error frame when a request
// fails after early HTTP 200 keepalive commit.
func (a *anthropicMessagesAdapter) writeEarlySSEError(status int, errType, code, msg string, paced *unlimitedPacedTiming) {
	if !a.stream || a.replayBody || a.streamDone {
		return
	}
	a.earlySSE = false
	a.poisoned = true
	poisonDedupeCapture(a.dst)
	typ := anthropicErrorTypeFromOpenAI(errType, code)
	if msg == "" {
		msg = "Request failed"
	}
	retryable := gatewayRetryable(code)
	errObj := map[string]any{
		"type":      typ,
		"message":   msg,
		"code":      code,
		"retryable": retryable,
	}
	applyUnlimitedPacedSSEFields(errObj, code, paced)
	a.emitSSE("error", map[string]any{
		"type":  "error",
		"error": errObj,
	})
	a.streamDone = true
	a.flush()
}

// markEarlySSEDisconnected marks the stream done on client disconnect during
// an early keepalive hold so finish() does not emit a trailing error event.
func (a *anthropicMessagesAdapter) markEarlySSEDisconnected() {
	a.earlySSE = false
	a.poisoned = true
	poisonDedupeCapture(a.dst)
	a.streamDone = true
}

func (a *anthropicMessagesAdapter) hasEmittedContentBlock() bool {
	return a != nil && a.emittedContentBlock
}

func (a *anthropicMessagesAdapter) Flush() {
	if a.stream {
		a.flush()
	}
}

func (a *anthropicMessagesAdapter) Unwrap() http.ResponseWriter { return a.dst }

func (a *anthropicMessagesAdapter) drainDedupeCapture() []byte {
	out := a.dedupeCapture
	a.dedupeCapture = nil
	return out
}

func (a *anthropicMessagesAdapter) dedupeCleanSSEError(code string) bool {
	return a.stream && gatewayCleanLengthTruncationTerminalCode(code)
}

func (a *anthropicMessagesAdapter) finish() {
	if a.replayBody {
		return
	}
	if a.stream {
		if a.status != 0 && a.status != http.StatusOK {
			a.writeBufferedAnthropicError(a.status)
			return
		}
		if a.lineBuf.Len() > 0 && a.status == http.StatusOK {
			a.handleChatStreamLine(a.lineBuf.String())
			a.lineBuf.Reset()
		}
		return
	}
	status := a.status
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		a.writeBufferedAnthropicError(status)
		return
	}
	if a.wroteBody {
		return
	}
	if a.writeErr == nil && a.prepared == nil {
		body, err := a.translateNonStreamingResponse(a.body.Bytes())
		if err != nil {
			a.dst.Header().Del(malibuTEEHeader)
			writeAnthropicMessagesError(a.dst, http.StatusBadGateway, "api_error", "invalid_provider_response", "Service returned an invalid response. Please try again.")
			return
		}
		a.dst.Header().Set("Content-Type", "application/json")
		a.dst.WriteHeader(http.StatusOK)
		a.writeBytes(body)
	}
}

func (a *anthropicMessagesAdapter) writeBufferedAnthropicError(status int) {
	if a.wroteBody {
		return
	}
	outStatus, typ, code, msg, retryable := anthropicErrorFromUpstream(status, a.body.Bytes())
	a.dst.Header().Del("Content-Length")
	if code == toolCallsDroppedCode {
		// SPEC-018 §3.1.1: the turn is billed, so its usage stays beside
		// the error, as on /v1/chat/completions.
		var billed struct {
			Usage *tokenUsage `json:"usage"`
		}
		setGatewayRetryAfter(a.dst, outStatus, code, retryable)
		payload := map[string]any{
			"type":  "error",
			"error": map[string]any{"type": typ, "message": msg, "code": code, "retryable": retryable},
		}
		if json.Unmarshal(a.body.Bytes(), &billed) == nil && billed.Usage != nil {
			payload["usage"] = anthropicUsageFromChat(*billed.Usage)
		}
		body, _ := json.Marshal(payload)
		a.dst.Header().Set("Content-Type", "application/json")
		a.dst.WriteHeader(outStatus)
		// Through writeBytes, so the id-less dedupe captures the reply.
		a.writeBytes(append(body, '\n'))
		a.wroteBody = true
		return
	}
	writeAnthropicMessagesErrorWithParam(a.dst, outStatus, typ, code, msg, a.errorParam, retryable)
	a.errorParam = ""
	a.wroteBody = true
}

func (a *anthropicMessagesAdapter) prepareNonStreamingResponse(body []byte) error {
	translated, err := a.translateNonStreamingResponse(body)
	if err != nil {
		return err
	}
	a.prepared = translated
	return nil
}

func (a *anthropicMessagesAdapter) setPromptEstimate(promptTokens int64) {
	if promptTokens < 0 {
		promptTokens = 0
	}
	a.startUsage.InputTokens = promptTokens
}

func (a *anthropicMessagesAdapter) setStartUsage(u anthropicUsage) {
	if u.InputTokens < 0 {
		u.InputTokens = 0
	}
	if u.CacheCreationInputTokens < 0 {
		u.CacheCreationInputTokens = 0
	}
	if u.CacheReadInputTokens < 0 {
		u.CacheReadInputTokens = 0
	}
	u.OutputTokens = 0
	a.startUsage = u
}

func (a *anthropicMessagesAdapter) setFallbackStreamUsage(promptTokens, completionTokens int64) {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	if a.streamUsage == nil {
		a.streamUsage = &anthropicUsage{InputTokens: promptTokens, OutputTokens: completionTokens}
	}
}

func (a *anthropicMessagesAdapter) translateRequest(header http.Header, body []byte) ([]byte, *anthropicMessagesTranslationError) {
	// SPEC-006 §20 (#2107 D3): `anthropic-beta` tokens and unknown top-level
	// keys are accepted and ignored, as SDK clients send both by default.
	// `provider` is the exception (§5.4.6 item 5).
	_ = header
	if anthropicRawHasDuplicateKeys(body) {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: "request body contains duplicate keys"}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request_body", message: "Malformed JSON"}
	}
	for key, value := range raw {
		switch key {
		case "model", "models", "max_tokens", "system", "messages", "tools", "tool_choice", "stream", "stop_sequences", "temperature", "top_p", "metadata", "service_tier", "thinking", "output_config", "output_format":
		case "top_k":
			return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "top_k is not supported"}
		case "provider":
			// Not ignored like other unknown keys: it states routing or
			// privacy constraints that this gateway would not apply.
			if !jsonRawIsEmptyValue(value) {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_parameter", message: providerFieldUnsupportedMessage, param: "provider"}
			}
		default:
			// Unknown keys (anthropic_beta, container, context_management,
			// mcp_servers, ...) are ignored, never forwarded. A case variant
			// of a known key is ambiguous and stays an error.
			for _, known := range anthropicKnownTopLevelKeys {
				if strings.EqualFold(key, known) {
					return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: fmt.Sprintf("%s is not supported", key)}
				}
			}
		}
		if anthropicRawHasDuplicateKeys(value) {
			return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: fmt.Sprintf("%s contains duplicate keys", key)}
		}
	}
	if err := anthropicValidateRequestRawTypes(raw); err != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: err.Error()}
	}
	if err := anthropicValidateNestedRequest(raw); err != nil {
		var typed *anthropicMessagesTranslationError
		if errors.As(err, &typed) {
			return nil, typed
		}
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: err.Error()}
	}
	var req struct {
		Model         string                  `json:"model"`
		Models        json.RawMessage         `json:"models"`
		MaxTokens     *int64                  `json:"max_tokens"`
		System        json.RawMessage         `json:"system"`
		Messages      []anthropicInputMessage `json:"messages"`
		Tools         []map[string]any        `json:"tools"`
		ToolChoice    any                     `json:"tool_choice"`
		Stream        bool                    `json:"stream"`
		StopSequences []string                `json:"stop_sequences"`
		Temperature   any                     `json:"temperature"`
		TopP          any                     `json:"top_p"`
		Thinking      json.RawMessage         `json:"thinking"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request_body", message: "Malformed JSON"}
	}
	candidates, candErr := extractChatModelCandidatesWithPolicy(req.Models, req.Model, a.runtimePolicy)
	if candErr != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: candErr.Error()}
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = candidates[0]
	}
	if req.MaxTokens == nil || *req.MaxTokens < 0 {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: "max_tokens is required"}
	}
	if len(req.Messages) == 0 {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: "messages is required"}
	}
	normalized, normErr := anthropicNormalizeSystemMessages(req.Messages)
	if normErr != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: normErr.Error()}
	}
	req.Messages = normalized
	strippedSystem, stripErr := anthropicStripToolAdditions(req.System)
	if stripErr != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "system: " + stripErr.Error()}
	}
	req.System = strippedSystem
	a.guaranteedToolSelection = false
	a.hasTools = len(req.Tools) > 0
	a.hasToolResultImages = anthropicMessagesHaveToolResultImages(req.Messages)
	includeToolImages := a.hasToolResultImages
	if a.hasToolResultImages && a.modelSupportsVision != nil {
		includeToolImages = a.modelSupportsVision(candidates, a.hasTools)
	}
	a.includeToolImages = includeToolImages
	systemMessages, err := anthropicSystemToChatMessages(req.System)
	if err != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: err.Error()}
	}
	messages, err := anthropicMessagesToChatMessages(req.Messages, includeToolImages)
	if err != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: err.Error()}
	}
	chatMessages := append(systemMessages, messages...)
	chat := map[string]any{
		"model":      req.Model,
		"max_tokens": *req.MaxTokens,
		"messages":   chatMessages,
		"stream":     req.Stream,
	}
	if len(req.Models) > 0 {
		chat["models"] = req.Models
	}
	if req.Temperature != nil {
		chat["temperature"] = req.Temperature
	}
	if req.TopP != nil {
		chat["top_p"] = req.TopP
	}
	if len(req.StopSequences) > 0 {
		chat["stop"] = req.StopSequences
	}
	thinkingEnabled, reasoningEffort, err := anthropicThinkingToReasoningEffort(req.Thinking)
	if err != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: err.Error()}
	}
	if reasoningEffort != "" {
		chat["reasoning_effort"] = reasoningEffort
	}
	a.thinkingRequested = thinkingEnabled
	var chatTools []map[string]any
	if err := anthropicApplyOutputConfig(raw, chat, reasoningEffort, req.Thinking); err != nil {
		return nil, err
	}
	a.adaptiveEffortDefaulted = anthropicIsAdaptiveWithoutExplicitEffort(req.Thinking, raw)
	a.thinkingAdaptive = anthropicThinkingIsAdaptive(req.Thinking)
	if len(req.Tools) > 0 {
		tools, err := anthropicToolsToChatTools(req.Tools)
		if err != nil {
			var typed *anthropicMessagesTranslationError
			if errors.As(err, &typed) {
				return nil, typed
			}
			return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: err.Error()}
		}
		chat["tools"] = tools
		chatTools = tools
	}
	if req.ToolChoice != nil {
		toolChoice, parallelToolCalls, err := anthropicToolChoiceToChatToolChoice(req.ToolChoice)
		if err != nil {
			return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: err.Error()}
		}
		// Validate against the translated function set before entering billing.
		if toolChoice == "required" && len(chatTools) == 0 {
			return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_tools", message: "tool_choice requires at least one function tool"}
		}
		if named, ok := toolChoice.(map[string]any); ok {
			function := named["function"].(map[string]any)
			if !responsesChatToolsContainName(chatTools, function["name"].(string)) {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_tools", message: "tool_choice references an unavailable function"}
			}
		}
		a.guaranteedToolSelection = toolChoice != "auto" && toolChoice != "none"
		chat["tool_choice"] = toolChoice
		if parallelToolCalls != nil {
			chat["parallel_tool_calls"] = *parallelToolCalls
		}
	}
	translated, err := json.Marshal(chat)
	if err != nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: "Could not encode translated request"}
	}
	a.model = req.Model
	a.stream = req.Stream
	a.promptCacheKey = anthropicMetadataUserID(raw["metadata"])
	a.stopSequences = anthropicNonEmptyStopSequences(req.StopSequences)
	a.maxStopSequenceLen = anthropicMaxStopSequenceLen(a.stopSequences)
	a.nativeHints.Store(extractAnthropicNativeHintsWithOptions(req.System, req.Tools, req.Messages, len(systemMessages), includeToolImages))
	return translated, nil
}

type anthropicInputMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func anthropicValidateRequestRawTypes(raw map[string]json.RawMessage) error {
	if v, ok := raw["model"]; ok {
		if err := anthropicValidateRawString(v, "model"); err != nil {
			return err
		}
	}
	if v, ok := raw["max_tokens"]; ok {
		if err := anthropicValidateRawInteger(v, "max_tokens"); err != nil {
			return err
		}
	}
	if v, ok := raw["stream"]; ok {
		if err := anthropicValidateRawBool(v, "stream"); err != nil {
			return err
		}
	}
	if v, ok := raw["temperature"]; ok {
		if err := anthropicValidateRawNumber(v, "temperature"); err != nil {
			return err
		}
	}
	if v, ok := raw["top_p"]; ok {
		if err := anthropicValidateRawNumber(v, "top_p"); err != nil {
			return err
		}
	}
	if v, ok := raw["stop_sequences"]; ok {
		if err := anthropicValidateRawStringArray(v, "stop_sequences"); err != nil {
			return err
		}
	}
	if v, ok := raw["metadata"]; ok && !anthropicRawIsNull(v) {
		if _, err := anthropicRawObject(v); err != nil {
			return fmt.Errorf("metadata must be an object")
		}
	}
	if v, ok := raw["service_tier"]; ok && !anthropicRawIsNull(v) {
		if err := anthropicValidateRawString(v, "service_tier"); err != nil {
			return err
		}
	}
	if v, ok := raw["output_config"]; ok && !anthropicRawIsNull(v) {
		if _, err := anthropicRawObject(v); err != nil {
			return fmt.Errorf("output_config must be an object")
		}
	}
	if v, ok := raw["output_format"]; ok && !anthropicRawIsNull(v) {
		if _, err := anthropicRawObject(v); err != nil {
			return fmt.Errorf("output_format must be an object")
		}
	}
	return nil
}

func anthropicApplyOutputConfig(raw map[string]json.RawMessage, chat map[string]any, existingEffort string, rawThinking json.RawMessage) *anthropicMessagesTranslationError {
	var cfgFormat map[string]any
	if cfgRaw, ok := raw["output_config"]; ok && !anthropicRawIsNull(cfgRaw) {
		var cfg map[string]any
		if err := json.Unmarshal(cfgRaw, &cfg); err != nil || cfg == nil {
			return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "output_config must be an object"}
		}
		for k := range cfg {
			if k != "format" && k != "effort" {
				return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: fmt.Sprintf("output_config.%s is not supported", k)}
			}
		}
		if effortRaw, ok := cfg["effort"]; ok && effortRaw != nil {
			effort, ok := effortRaw.(string)
			if !ok {
				return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "output_config.effort must be a string"}
			}
			effort = strings.ToLower(strings.TrimSpace(effort))
			switch effort {
			case "low", "medium", "high", "xhigh", "max":
				if existingEffort == "none" {
					return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "output_config.effort cannot be set when thinking is disabled"}
				}
				var t struct {
					Type string `json:"type"`
				}
				if existingEffort != "" {
					_ = json.Unmarshal(rawThinking, &t)
				}
				if t.Type == "enabled" && effort != existingEffort {
					return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "output_config.effort conflicts with explicit thinking.type=enabled effort"}
				}
				if existingEffort == "" || t.Type == "adaptive" {
					chat["reasoning_effort"] = effort
				}
			default:
				return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: fmt.Sprintf("output_config.effort %q is not supported", effort)}
			}
		}
		if fmtRaw, ok := cfg["format"]; ok && fmtRaw != nil {
			m, ok := fmtRaw.(map[string]any)
			if !ok {
				return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "output_config.format must be an object"}
			}
			cfgFormat = m
		}
	}
	var legacyFormat map[string]any
	if fmtRaw, ok := raw["output_format"]; ok && !anthropicRawIsNull(fmtRaw) {
		var m map[string]any
		if err := json.Unmarshal(fmtRaw, &m); err != nil || m == nil {
			return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "output_format must be an object"}
		}
		legacyFormat = m
	}
	var selectedRF map[string]any
	if cfgFormat != nil {
		rf, err := anthropicFormatToChatResponseFormat(cfgFormat, "output_config.format")
		if err != nil {
			return err
		}
		selectedRF = rf
	}
	if legacyFormat != nil {
		rf, err := anthropicFormatToChatResponseFormat(legacyFormat, "output_format")
		if err != nil {
			return err
		}
		if cfgFormat != nil {
			b1, _ := json.Marshal(selectedRF)
			b2, _ := json.Marshal(rf)
			if !bytes.Equal(b1, b2) {
				return &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: "output_config.format and output_format must match when both are provided"}
			}
		}
		selectedRF = rf
	}
	if selectedRF != nil {
		chat["response_format"] = selectedRF
	}
	return nil
}

func anthropicThinkingIsAdaptive(rawThinking json.RawMessage) bool {
	if len(bytes.TrimSpace(rawThinking)) == 0 || anthropicRawIsNull(rawThinking) {
		return false
	}
	var t struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(rawThinking, &t); err != nil {
		return false
	}
	return t.Type == "adaptive"
}

func anthropicIsAdaptiveWithoutExplicitEffort(rawThinking json.RawMessage, raw map[string]json.RawMessage) bool {
	if len(bytes.TrimSpace(rawThinking)) == 0 || anthropicRawIsNull(rawThinking) {
		return false
	}
	var t struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(rawThinking, &t); err != nil || t.Type != "adaptive" {
		return false
	}
	if cfgRaw, ok := raw["output_config"]; ok && !anthropicRawIsNull(cfgRaw) {
		var cfg map[string]json.RawMessage
		if err := json.Unmarshal(cfgRaw, &cfg); err == nil {
			if effRaw, hasEff := cfg["effort"]; hasEff && !anthropicRawIsNull(effRaw) {
				return false
			}
		}
	}
	return true
}

func anthropicFormatToChatResponseFormat(format map[string]any, field string) (map[string]any, *anthropicMessagesTranslationError) {
	rawType, hasType := format["type"]
	if !hasType || rawType == nil {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: field + ".type is required"}
	}
	typ, ok := rawType.(string)
	if !ok {
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: field + ".type must be a string"}
	}
	typ = strings.TrimSpace(typ)
	switch typ {
	case "text":
		for k := range format {
			if k != "type" {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: fmt.Sprintf("%s.%s is not supported", field, k)}
			}
		}
		return nil, nil
	case "json_object":
		for k := range format {
			if k != "type" {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: fmt.Sprintf("%s.%s is not supported for json_object", field, k)}
			}
		}
		return map[string]any{"type": "json_object"}, nil
	case "json_schema":
		allowedKeys := map[string]bool{
			"type": true, "name": true, "description": true, "schema": true, "strict": true,
		}
		for k := range format {
			if !allowedKeys[k] {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: fmt.Sprintf("%s.%s is not supported", field, k)}
			}
		}
		rawSchema, hasSchema := format["schema"]
		schema, ok := rawSchema.(map[string]any)
		if !hasSchema || !ok || schema == nil {
			return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: field + ".schema must be an object"}
		}
		name := "anthropic_output"
		if rawName, hasName := format["name"]; hasName && rawName != nil {
			parsedName, ok := rawName.(string)
			if !ok || strings.TrimSpace(parsedName) == "" {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: field + ".name must be a non-empty string"}
			}
			name = parsedName
		}
		jsonSchema := map[string]any{
			"name":   name,
			"schema": schema,
		}
		if rawDesc, hasDesc := format["description"]; hasDesc && rawDesc != nil {
			desc, ok := rawDesc.(string)
			if !ok {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: field + ".description must be a string"}
			}
			if desc != "" {
				jsonSchema["description"] = desc
			}
		}
		if rawStrict, hasStrict := format["strict"]; hasStrict && rawStrict != nil {
			strict, ok := rawStrict.(bool)
			if !ok {
				return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: field + ".strict must be a boolean"}
			}
			jsonSchema["strict"] = strict
		}
		return map[string]any{
			"type":        "json_schema",
			"json_schema": jsonSchema,
		}, nil
	default:
		return nil, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "unsupported_content_shape", message: fmt.Sprintf("%s.type %q is not supported", field, typ)}
	}
}

const anthropicOmittedToolResultImagePlaceholder = "[image omitted: model does not support image inputs]"

// anthropicCoordinatorSupportsVision determines whether a coordinator-fleet
// candidate should receive tool_result images. Because the coordinator buyer API
// rejects vision+tools combinations (400 unsupported_media), tool-bearing
// coordinator requests always return false so tool_result images degrade cleanly
// to text placeholders instead of failing the turn. Unknown models fail closed.
func (s *Server) anthropicCoordinatorSupportsVision(ctx context.Context, candModel string, hasTools bool) bool {
	if hasTools {
		return false
	}
	if knownVision, known := s.coordinatorModelSupportsVision(candModel); known {
		return knownVision
	}
	s.ensureCoordinatorReasoningCache(ctx)
	if knownVision, known := s.coordinatorModelSupportsVision(candModel); known {
		return knownVision
	}
	return false
}

func (s *Server) anthropicCandidateSupportsVision(ctx context.Context, r *http.Request, candModel string, hasTools bool) bool {
	if s == nil {
		return true
	}
	candModel = strings.TrimSpace(candModel)
	if candModel == "" {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if resolved, _, ok := s.resolveReasoningModelAlias(ctx, candModel); ok {
		candModel = resolved
	}
	if s.routerBackend != nil {
		if modelCfg, isRouted, err := s.willDispatchRouted(ctx, r, candModel); err == nil {
			if !isRouted {
				return s.anthropicCoordinatorSupportsVision(ctx, candModel, hasTools)
			}
			return modelCfg.Vision
		}
		if modelCfg, ok := s.routerBackend.matchModel(candModel); ok {
			return modelCfg.Vision
		}
		return false
	}
	return s.anthropicCoordinatorSupportsVision(ctx, candModel, hasTools)
}

func (s *Server) anthropicModelSupportsVisionLocal(r *http.Request) func(candidates []string, hasTools bool) bool {
	return func(candidates []string, hasTools bool) bool {
		if s == nil || len(candidates) == 0 {
			return true
		}
		ctx := context.Background()
		if r != nil {
			ctx = r.Context()
		}
		resolved := make([]resolvedChatCandidate, 0, len(candidates))
		for _, c := range candidates {
			trimmed := strings.TrimSpace(c)
			if trimmed == "" {
				continue
			}
			if base, eff, ok := s.resolveReasoningModelAlias(ctx, trimmed); ok {
				resolved = append(resolved, resolvedChatCandidate{rawModel: trimmed, model: base, aliasEffort: eff})
			} else {
				resolved = append(resolved, resolvedChatCandidate{rawModel: trimmed, model: trimmed})
			}
		}
		if len(resolved) == 0 {
			return true
		}
		if r != nil {
			trustTier, present, trustErr, _ := parseExplicitMalibuTrustHeader(r)
			if trustErr != "" {
				trustTier = ""
			} else if !present {
				trustTier = trustTierFromContext(ctx)
			}
			sortMode, sortErr, _ := parseMalibuSortHeader(r)
			if sortErr != "" {
				sortMode = ""
			}
			if trustTierRequiresRoutedTier(trustTier) {
				r = r.WithContext(withTrustTier(ctx, trustTier))
				ctx = r.Context()
			}
			if sortMode == sortModePrivacy && trustTier != trustTierTEE {
				resolved = s.filterPrivacyResolvedCandidates(resolved)
			}
			if trustTierRequiresRoutedTier(trustTier) {
				resolved = s.filterTrustResolvedCandidates(resolved, trustTier)
			}
			if len(resolved) > 1 && sortMode != "" {
				resolved = s.sortResolvedCandidateModels(ctx, resolved, sortMode)
			}
		}
		if len(resolved) == 0 {
			return true
		}
		return s.anthropicCandidateSupportsVision(ctx, r, resolved[0].model, hasTools)
	}
}

func anthropicValidateNestedRequest(raw map[string]json.RawMessage) error {
	budget := &routedVisionBudget{}
	if system := raw["system"]; len(bytes.TrimSpace(system)) > 0 && !anthropicRawIsNull(system) {
		if err := anthropicValidateContentRaw("system", system, "system", budget); err != nil {
			return err
		}
	}
	if messagesRaw := raw["messages"]; len(bytes.TrimSpace(messagesRaw)) > 0 {
		var messages []json.RawMessage
		if err := json.Unmarshal(messagesRaw, &messages); err != nil {
			return fmt.Errorf("messages must be an array")
		}
		for i, msgRaw := range messages {
			m, err := anthropicRawObject(msgRaw)
			if err != nil {
				return fmt.Errorf("messages[%d] must be an object", i)
			}
			if err := anthropicRejectUnknownKeys(m, fmt.Sprintf("messages[%d]", i), "role", "content"); err != nil {
				return err
			}
			var role string
			if rawRole, ok := m["role"]; ok {
				var err error
				role, err = anthropicRawString(rawRole, fmt.Sprintf("messages[%d].role", i))
				if err != nil {
					return err
				}
				role = strings.TrimSpace(role)
			}
			if content, ok := m["content"]; ok {
				if err := anthropicValidateContentRaw(fmt.Sprintf("messages[%d].content", i), content, role, budget); err != nil {
					return err
				}
			}
		}
	}
	if toolsRaw := raw["tools"]; len(bytes.TrimSpace(toolsRaw)) > 0 {
		var tools []json.RawMessage
		if err := json.Unmarshal(toolsRaw, &tools); err != nil {
			return fmt.Errorf("tools must be an array")
		}
		for i, toolRaw := range tools {
			m, err := anthropicRawObject(toolRaw)
			if err != nil {
				return fmt.Errorf("tools[%d] must be an object", i)
			}
			// Server tools (web search, code execution, bash, computer use,
			// text editor and the like) carry unpriced fees: refuse them
			// before any other field check.
			if v, ok := m["type"]; ok && !anthropicRawIsNull(v) {
				var typ string
				if err := json.Unmarshal(v, &typ); err == nil && typ != "" && typ != "custom" {
					return anthropicUnsupportedToolTypeError(i, typ)
				}
			}
			if err := anthropicRejectUnknownKeys(m, fmt.Sprintf("tools[%d]", i), "type", "name", "description", "input_schema", "cache_control"); err != nil {
				return err
			}
			if v, ok := m["type"]; ok {
				if err := anthropicValidateRawString(v, fmt.Sprintf("tools[%d].type", i)); err != nil {
					return err
				}
			}
			if v, ok := m["name"]; ok {
				if err := anthropicValidateRawString(v, fmt.Sprintf("tools[%d].name", i)); err != nil {
					return err
				}
			}
			if v, ok := m["description"]; ok {
				if err := anthropicValidateRawString(v, fmt.Sprintf("tools[%d].description", i)); err != nil {
					return err
				}
			}
			if v, ok := m["input_schema"]; ok && !anthropicRawIsNull(v) {
				if _, err := anthropicRawObject(v); err != nil {
					return fmt.Errorf("tools[%d].input_schema must be an object", i)
				}
			}
			if v, ok := m["cache_control"]; ok {
				if err := anthropicValidateCacheControlRaw(fmt.Sprintf("tools[%d].cache_control", i), v); err != nil {
					return err
				}
			}
		}
	}
	if choiceRaw := raw["tool_choice"]; len(bytes.TrimSpace(choiceRaw)) > 0 && !anthropicRawIsNull(choiceRaw) {
		m, err := anthropicRawObject(choiceRaw)
		if err != nil {
			return fmt.Errorf("tool_choice must be an object")
		}
		if err := anthropicRejectUnknownKeys(m, "tool_choice", "type", "name", "disable_parallel_tool_use"); err != nil {
			return err
		}
		if v, ok := m["type"]; ok {
			if err := anthropicValidateRawString(v, "tool_choice.type"); err != nil {
				return err
			}
		}
		if v, ok := m["name"]; ok {
			if err := anthropicValidateRawString(v, "tool_choice.name"); err != nil {
				return err
			}
		}
		if v, ok := m["disable_parallel_tool_use"]; ok {
			if err := anthropicValidateRawBool(v, "tool_choice.disable_parallel_tool_use"); err != nil {
				return err
			}
		}
	}
	return nil
}

func anthropicValidateContentRaw(path string, raw json.RawMessage, role string, budget *routedVisionBudget) error {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return fmt.Errorf("%s must be a string or content block array", path)
	}
	for i, blockRaw := range blocks {
		m, err := anthropicRawObject(blockRaw)
		if err != nil {
			return fmt.Errorf("%s[%d] must be an object", path, i)
		}
		var typ string
		if rawType, ok := m["type"]; ok {
			var err error
			typ, err = anthropicRawString(rawType, fmt.Sprintf("%s[%d].type", path, i))
			if err != nil {
				return err
			}
		}
		blockPath := fmt.Sprintf("%s[%d]", path, i)
		switch typ {
		case "text":
			if err := anthropicRejectUnknownKeys(m, blockPath, "type", "text", "cache_control", "citations"); err != nil {
				return err
			}
			if v, ok := m["text"]; ok {
				if err := anthropicValidateRawString(v, blockPath+".text"); err != nil {
					return err
				}
			}
			if v, ok := m["cache_control"]; ok {
				if err := anthropicValidateCacheControlRaw(blockPath+".cache_control", v); err != nil {
					return err
				}
			}
			if v, ok := m["citations"]; ok && !anthropicRawIsNull(v) {
				if role != "assistant" {
					return fmt.Errorf("%s.citations is not supported", blockPath)
				}
				var citations []json.RawMessage
				if err := json.Unmarshal(v, &citations); err != nil {
					return fmt.Errorf("%s.citations must be an array of objects", blockPath)
				}
				for idx, elem := range citations {
					if _, err := anthropicRawObject(elem); err != nil {
						return fmt.Errorf("%s.citations[%d] must be an object", blockPath, idx)
					}
				}
			}
		case "tool_use":
			if role != "assistant" {
				return fmt.Errorf("%s.type %q is not supported", blockPath, typ)
			}
			if err := anthropicRejectUnknownKeys(m, blockPath, "type", "id", "name", "input", "cache_control"); err != nil {
				return err
			}
			if v, ok := m["id"]; ok {
				if err := anthropicValidateRawString(v, blockPath+".id"); err != nil {
					return err
				}
			}
			if v, ok := m["name"]; ok {
				if err := anthropicValidateRawString(v, blockPath+".name"); err != nil {
					return err
				}
			}
			if v, ok := m["input"]; ok && !anthropicRawIsNull(v) {
				if _, err := anthropicRawObject(v); err != nil {
					return fmt.Errorf("%s.input must be an object", blockPath)
				}
			}
			if v, ok := m["cache_control"]; ok {
				if err := anthropicValidateCacheControlRaw(blockPath+".cache_control", v); err != nil {
					return err
				}
			}
		case "tool_result":
			if role == "assistant" || role == "system" {
				return fmt.Errorf("%s.type %q is not supported", blockPath, typ)
			}
			if err := anthropicRejectUnknownKeys(m, blockPath, "type", "tool_use_id", "content", "is_error", "cache_control"); err != nil {
				return err
			}
			if v, ok := m["tool_use_id"]; ok {
				if err := anthropicValidateRawString(v, blockPath+".tool_use_id"); err != nil {
					return err
				}
			}
			if v, ok := m["is_error"]; ok {
				if err := anthropicValidateRawBool(v, blockPath+".is_error"); err != nil {
					return err
				}
			}
			if content, ok := m["content"]; ok {
				if err := anthropicValidateToolResultContentRaw(blockPath+".content", content, budget); err != nil {
					return err
				}
			}
			if v, ok := m["cache_control"]; ok {
				if err := anthropicValidateCacheControlRaw(blockPath+".cache_control", v); err != nil {
					return err
				}
			}
		case "tool_addition":
			// Claude Code announces an already-listed tool inside system
			// content; conversion drops the block.
			if role != "system" {
				return fmt.Errorf("%s.type %q is not supported", blockPath, typ)
			}
			// Other keys are tolerated: the block is dropped before forwarding.
			if v, ok := m["tool"]; ok {
				if _, err := anthropicRawObject(v); err != nil {
					return fmt.Errorf("%s.tool must be an object", blockPath)
				}
			}
			if v, ok := m["cache_control"]; ok {
				if err := anthropicValidateCacheControlRaw(blockPath+".cache_control", v); err != nil {
					return err
				}
			}
		case "thinking", "redacted_thinking":
			// Prior thinking blocks an SDK client echoes back are accepted.
			// `thinking` text becomes the assistant message's
			// reasoning_content (SPEC-006-R025); `redacted_thinking` data and
			// signatures are preserved for native Claude routes and dropped for
			// OpenAI-compatible upstreams.
			if role != "assistant" {
				return fmt.Errorf("%s.type %q is not supported", blockPath, typ)
			}
			if err := anthropicRejectUnknownKeys(m, blockPath, "type", "thinking", "signature", "data", "cache_control"); err != nil {
				return err
			}
			if v, ok := m["thinking"]; ok && !anthropicRawIsNull(v) {
				if err := anthropicValidateRawString(v, blockPath+".thinking"); err != nil {
					return err
				}
			}
			if v, ok := m["signature"]; ok && !anthropicRawIsNull(v) {
				if err := anthropicValidateRawString(v, blockPath+".signature"); err != nil {
					return err
				}
			}
			if v, ok := m["data"]; ok && !anthropicRawIsNull(v) {
				if err := anthropicValidateRawString(v, blockPath+".data"); err != nil {
					return err
				}
			}
			if v, ok := m["cache_control"]; ok {
				if err := anthropicValidateCacheControlRaw(blockPath+".cache_control", v); err != nil {
					return err
				}
			}
		case "image":
			if role != "user" {
				return fmt.Errorf("%s.type %q is not supported", blockPath, typ)
			}
			if err := anthropicValidateImageBlockRaw(blockPath, m, budget); err != nil {
				return err
			}
		case "document", "file":
			return fmt.Errorf("%s content is not supported", typ)
		default:
			return fmt.Errorf("%s.type %q is not supported", blockPath, typ)
		}
	}
	return nil
}

func anthropicValidateImageBlockRaw(blockPath string, m map[string]json.RawMessage, budget *routedVisionBudget) error {
	if err := anthropicRejectUnknownKeys(m, blockPath, "type", "source", "cache_control"); err != nil {
		return err
	}
	if v, ok := m["cache_control"]; ok {
		if err := anthropicValidateCacheControlRaw(blockPath+".cache_control", v); err != nil {
			return err
		}
	}
	srcRaw, ok := m["source"]
	if !ok {
		return fmt.Errorf("%s.source is required", blockPath)
	}
	src, err := anthropicRawObject(srcRaw)
	if err != nil {
		return fmt.Errorf("%s.source must be an object", blockPath)
	}
	var srcType string
	if v, ok := src["type"]; !ok || json.Unmarshal(v, &srcType) != nil {
		return fmt.Errorf("%s.source.type must be a string", blockPath)
	}
	if srcType != "base64" && srcType != "url" {
		return fmt.Errorf("%s.source.type %q is not supported", blockPath, srcType)
	}
	if budget != nil {
		budget.imageCount++
		if budget.imageCount > routedMaxImagePartsPerRequest {
			return fmt.Errorf("%s exceeds maximum of %d images per request", blockPath, routedMaxImagePartsPerRequest)
		}
	}
	switch srcType {
	case "base64":
		if err := anthropicRejectUnknownKeys(src, blockPath+".source", "type", "media_type", "data"); err != nil {
			return err
		}
		var mediaType, data string
		if v, ok := src["media_type"]; !ok || json.Unmarshal(v, &mediaType) != nil {
			return fmt.Errorf("%s.source.media_type must be a string", blockPath)
		}
		switch mediaType {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
		default:
			return fmt.Errorf("%s.source.media_type %q is not supported", blockPath, mediaType)
		}
		if v, ok := src["data"]; !ok || json.Unmarshal(v, &data) != nil || strings.TrimSpace(data) == "" {
			return fmt.Errorf("%s.source.data must be a non-empty string", blockPath)
		}
		if _, err := validateRoutedImageURL("data:"+mediaType+";base64,"+strings.TrimSpace(data), false, budget); err != nil {
			return fmt.Errorf("%s.source.data is invalid: %w", blockPath, err)
		}
	case "url":
		if err := anthropicRejectUnknownKeys(src, blockPath+".source", "type", "url"); err != nil {
			return err
		}
		var imgURL string
		if v, ok := src["url"]; !ok || json.Unmarshal(v, &imgURL) != nil || strings.TrimSpace(imgURL) == "" {
			return fmt.Errorf("%s.source.url must be a non-empty string", blockPath)
		}
		if _, err := validateRoutedImageURL(imgURL, true, budget); err != nil {
			return fmt.Errorf("%s.source.url is invalid: %w", blockPath, err)
		}
	default:
		return fmt.Errorf("%s.source.type %q is not supported", blockPath, srcType)
	}
	return nil
}

func anthropicValidateToolResultContentRaw(path string, raw json.RawMessage, budget *routedVisionBudget) error {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return fmt.Errorf("%s must be a string or content block array", path)
	}
	for i, blockRaw := range blocks {
		blockPath := fmt.Sprintf("%s[%d]", path, i)
		m, err := anthropicRawObject(blockRaw)
		if err != nil {
			return fmt.Errorf("%s must be an object", blockPath)
		}
		typRaw, hasType := m["type"]
		if !hasType {
			return fmt.Errorf("%s.type is required", blockPath)
		}
		typ, err := anthropicRawString(typRaw, blockPath+".type")
		if err != nil {
			return err
		}
		switch typ {
		case "text":
			if err := anthropicRejectUnknownKeys(m, blockPath, "type", "text", "cache_control", "citations"); err != nil {
				return err
			}
			v, hasText := m["text"]
			if !hasText || anthropicRawIsNull(v) {
				return fmt.Errorf("%s.text must be a string", blockPath)
			}
			if err := anthropicValidateRawString(v, blockPath+".text"); err != nil {
				return err
			}
			if v, ok := m["cache_control"]; ok {
				if err := anthropicValidateCacheControlRaw(blockPath+".cache_control", v); err != nil {
					return err
				}
			}
			if v, ok := m["citations"]; ok && !anthropicRawIsNull(v) {
				return fmt.Errorf("%s.citations is not supported", blockPath)
			}
		case "image":
			if err := anthropicValidateImageBlockRaw(blockPath, m, budget); err != nil {
				return err
			}
		case "document", "file":
			return fmt.Errorf("%s content is not supported", typ)
		default:
			return fmt.Errorf("%s.type %q is not supported", blockPath, typ)
		}
	}
	return nil
}

func anthropicValidateCacheControlRaw(path string, raw json.RawMessage) error {
	if len(bytes.TrimSpace(raw)) == 0 || anthropicRawIsNull(raw) {
		return nil
	}
	m, err := anthropicRawObject(raw)
	if err != nil {
		return fmt.Errorf("%s must be an object", path)
	}
	if err := anthropicRejectUnknownKeys(m, path, "type", "ttl"); err != nil {
		return err
	}
	typRaw, hasType := m["type"]
	if !hasType || anthropicRawIsNull(typRaw) {
		return fmt.Errorf("%s.type is required", path)
	}
	typ, err := anthropicRawString(typRaw, path+".type")
	if err != nil {
		return err
	}
	if typ != "ephemeral" {
		return fmt.Errorf("%s.type %q is not supported", path, typ)
	}
	if ttlRaw, ok := m["ttl"]; ok && !anthropicRawIsNull(ttlRaw) {
		ttl, err := anthropicRawString(ttlRaw, path+".ttl")
		if err != nil {
			return err
		}
		if ttl != "5m" && ttl != "1h" {
			return fmt.Errorf("%s.ttl %q is not supported", path, ttl)
		}
	}
	return nil
}

func anthropicSystemToChatMessages(raw json.RawMessage) ([]map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 || anthropicRawIsNull(raw) {
		return nil, nil
	}
	text, err := anthropicContentToText(raw, true)
	if err != nil {
		return nil, fmt.Errorf("system: %w", err)
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	return []map[string]any{{"role": "system", "content": text}}, nil
}

func anthropicMessagesHaveToolResultImages(messages []anthropicInputMessage) bool {
	for _, msg := range messages {
		if strings.TrimSpace(msg.Role) != "user" {
			continue
		}
		var blocks []struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type != "tool_result" {
				continue
			}
			var inner []struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(block.Content, &inner) != nil {
				continue
			}
			for _, part := range inner {
				if part.Type == "image" {
					return true
				}
			}
		}
	}
	return false
}

func anthropicMessagesToChatMessages(messages []anthropicInputMessage, includeToolImages bool) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(messages))
	for i, msg := range messages {
		role := strings.TrimSpace(msg.Role)
		if role != "user" && role != "assistant" {
			return nil, fmt.Errorf("messages[%d].role must be user, assistant or system", i)
		}
		converted, err := anthropicMessageToChatMessages(role, msg.Content, includeToolImages)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		out = append(out, converted...)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("messages produced no chat messages")
	}
	return out, nil
}

// anthropicStripToolAdditions drops tool_addition blocks from a system
// content array. Claude Code sends them inside system messages to announce a
// tool that is already listed in tools, so they carry nothing to convert.
// Any other content (a string, null, other blocks) is returned unchanged.
func anthropicStripToolAdditions(raw json.RawMessage) (json.RawMessage, error) {
	var blocks []json.RawMessage
	if len(bytes.TrimSpace(raw)) == 0 || json.Unmarshal(raw, &blocks) != nil || blocks == nil {
		return raw, nil
	}
	kept := make([]json.RawMessage, 0, len(blocks))
	for _, b := range blocks {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(b, &head) == nil && head.Type == "tool_addition" {
			continue
		}
		kept = append(kept, b)
	}
	if len(kept) == len(blocks) {
		return raw, nil
	}
	return json.Marshal(kept)
}

// anthropicNormalizeSystemMessages accepts the role "system" messages that
// current Claude Code clients send inside messages. Many open-weight chat
// templates refuse a system message that is not first, so each one's text
// (tool_addition blocks dropped) joins the nearest user message: appended to
// the user message right before it, else merged into the next user message
// after its tool_result blocks and before its own content. System text after
// an assistant turn with no user message following is appended to the last
// user message, so an assistant prefill stays last. Text stays attached to
// the same user message on later turns. No system role reaches the chat sequence; a
// user message holding only tool results gains a user text message after
// its tool replies, a shape every route already handles.
// Conversion and native-hint extraction both read the normalized list, so
// their chat message indices stay aligned. A request without system messages
// is returned as is.
func anthropicNormalizeSystemMessages(messages []anthropicInputMessage) ([]anthropicInputMessage, error) {
	hasSystem := false
	for _, m := range messages {
		if strings.TrimSpace(m.Role) == "system" {
			hasSystem = true
			break
		}
	}
	if !hasSystem {
		return messages, nil
	}
	out := make([]anthropicInputMessage, 0, len(messages))
	var pending []string
	lastUser := -1
	for i, msg := range messages {
		role := strings.TrimSpace(msg.Role)
		if role == "system" {
			content, err := anthropicStripToolAdditions(msg.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			text, err := anthropicContentToText(content, true)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			if n := len(out); n > 0 && strings.TrimSpace(out[n-1].Role) == "user" && len(pending) == 0 {
				// Right after a user message: keep it there, before the
				// assistant turn, as the client ordered it.
				merged, err := anthropicMergeSystemText(out[n-1].Content, []string{text}, false)
				if err != nil {
					return nil, fmt.Errorf("messages[%d]: %w", i, err)
				}
				out[n-1] = anthropicInputMessage{Role: out[n-1].Role, Content: merged}
				continue
			}
			pending = append(pending, text)
			continue
		}
		if role == "user" && len(pending) > 0 {
			merged, err := anthropicMergeSystemText(msg.Content, pending, true)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			msg = anthropicInputMessage{Role: msg.Role, Content: merged}
			pending = nil
		}
		if role == "user" {
			lastUser = len(out)
		}
		out = append(out, msg)
	}
	if len(pending) > 0 {
		if lastUser < 0 {
			return nil, fmt.Errorf("messages must include a user message")
		}
		merged, err := anthropicMergeSystemText(out[lastUser].Content, pending, false)
		if err != nil {
			return nil, fmt.Errorf("messages: %w", err)
		}
		out[lastUser] = anthropicInputMessage{Role: out[lastUser].Role, Content: merged}
	}
	return out, nil
}

// anthropicMergeSystemText adds system texts as text blocks to user content:
// before the user's own blocks (after any tool_result blocks) when before is
// true, else at the end. String content becomes one text block.
func anthropicMergeSystemText(raw json.RawMessage, texts []string, before bool) (json.RawMessage, error) {
	var blocks []json.RawMessage
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		b, _ := json.Marshal(map[string]any{"type": "text", "text": str})
		blocks = []json.RawMessage{b}
	} else if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, fmt.Errorf("content must be a string or content block array")
	}
	added := make([]json.RawMessage, 0, len(texts))
	for _, t := range texts {
		sep := t + "\n\n"
		if !before {
			sep = "\n\n" + t
		}
		b, err := json.Marshal(map[string]any{"type": "text", "text": sep})
		if err != nil {
			return nil, err
		}
		added = append(added, b)
	}
	var merged []json.RawMessage
	if before {
		var results, rest []json.RawMessage
		for _, b := range blocks {
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(b, &head)
			if head.Type == "tool_result" {
				results = append(results, b)
			} else {
				rest = append(rest, b)
			}
		}
		merged = append(append(append(merged, results...), added...), rest...)
	} else {
		merged = append(append(merged, blocks...), added...)
	}
	return json.Marshal(merged)
}

func anthropicMessageToChatMessages(role string, raw json.RawMessage, includeToolImages bool) ([]map[string]any, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []map[string]any{{"role": role, "content": text}}, nil
	}
	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, fmt.Errorf("content must be a string or content block array")
	}
	if role == "assistant" {
		return anthropicAssistantBlocksToChat(blocks)
	}
	return anthropicUserBlocksToChat(blocks, includeToolImages)
}

func anthropicImageBlockToChatPart(block map[string]any) (map[string]any, error) {
	src, _ := block["source"].(map[string]any)
	srcType, _ := src["type"].(string)
	var urlVal string
	switch srcType {
	case "base64":
		mediaType, _ := src["media_type"].(string)
		data, _ := src["data"].(string)
		if strings.TrimSpace(mediaType) == "" || strings.TrimSpace(data) == "" {
			return nil, fmt.Errorf("image source base64 media_type and data are required")
		}
		urlVal = "data:" + strings.TrimSpace(mediaType) + ";base64," + strings.TrimSpace(data)
	case "url":
		rawURL, _ := src["url"].(string)
		if strings.TrimSpace(rawURL) == "" {
			return nil, fmt.Errorf("image source url is required")
		}
		urlVal = strings.TrimSpace(rawURL)
	default:
		return nil, fmt.Errorf("image source type %q is not supported", srcType)
	}
	return map[string]any{
		"type":      "image_url",
		"image_url": map[string]any{"url": urlVal},
	}, nil
}

func anthropicUserBlocksToChat(blocks []map[string]any, includeToolImages bool) ([]map[string]any, error) {
	toolMsgs := []map[string]any{}
	textParts := []string{}
	userParts := []map[string]any{}
	toolImageParts := []map[string]any{}
	hasUserImage := false
	for i, block := range blocks {
		typ, _ := block["type"].(string)
		switch typ {
		case "text":
			s, ok := block["text"].(string)
			if !ok {
				return nil, fmt.Errorf("content[%d].text must be a string", i)
			}
			if s != "" {
				textParts = append(textParts, s)
				userParts = append(userParts, map[string]any{"type": "text", "text": s})
			}
		case "image":
			imgPart, err := anthropicImageBlockToChatPart(block)
			if err != nil {
				return nil, fmt.Errorf("content[%d]: %w", i, err)
			}
			hasUserImage = true
			userParts = append(userParts, imgPart)
		case "tool_result":
			isError, _ := block["is_error"].(bool)
			toolUseID, _ := block["tool_use_id"].(string)
			if strings.TrimSpace(toolUseID) == "" {
				return nil, fmt.Errorf("content[%d].tool_use_id is required", i)
			}
			text, imgParts, err := anthropicToolResultContentToChat(block["content"], isError, includeToolImages)
			if err != nil {
				return nil, fmt.Errorf("content[%d]: %w", i, err)
			}
			toolMsgs = append(toolMsgs, map[string]any{"role": "tool", "tool_call_id": toolUseID, "content": text})
			if len(imgParts) > 0 {
				toolImageParts = append(toolImageParts, imgParts...)
			}
		case "document", "file":
			return nil, fmt.Errorf("%s content is not supported", typ)
		default:
			return nil, fmt.Errorf("content[%d].type %q is not supported", i, typ)
		}
	}
	// Emit all tool replies contiguously first so interleaved text/image
	// blocks never split assistant tool_calls from their role:tool responses.
	// Extracted tool_result images are prepended before trailing user text/images
	// inside the single follow-up role:user message so model vision input keeps
	// valid OpenAI tool/user turn ordering.
	out := toolMsgs
	if hasUserImage || len(toolImageParts) > 0 {
		combined := make([]map[string]any, 0, len(toolImageParts)+len(userParts))
		combined = append(combined, toolImageParts...)
		combined = append(combined, userParts...)
		out = append(out, map[string]any{"role": "user", "content": combined})
	} else if len(textParts) > 0 {
		out = append(out, map[string]any{"role": "user", "content": strings.Join(textParts, "")})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("user content produced no chat messages")
	}
	return out, nil
}

func anthropicAssistantBlocksToChat(blocks []map[string]any) ([]map[string]any, error) {
	textParts := []string{}
	thinkingParts := []string{}
	toolCalls := []map[string]any{}
	for i, block := range blocks {
		typ, _ := block["type"].(string)
		switch typ {
		case "text":
			s, ok := block["text"].(string)
			if !ok {
				return nil, fmt.Errorf("content[%d].text must be a string", i)
			}
			if s != "" {
				textParts = append(textParts, s)
			}
		case "tool_use":
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			if strings.TrimSpace(id) == "" || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("content[%d] tool_use id and name are required", i)
			}
			input, err := anthropicToolUseInput(block, i)
			if err != nil {
				return nil, err
			}
			args, err := json.Marshal(input)
			if err != nil {
				return nil, fmt.Errorf("content[%d].input could not be encoded", i)
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(args),
				},
			})
		case "thinking":
			if s, _ := block["thinking"].(string); s != "" {
				thinkingParts = append(thinkingParts, s)
			}
		case "redacted_thinking":
			// Opaque: see anthropicValidateContentRaw.
		default:
			return nil, fmt.Errorf("content[%d].type %q is not supported", i, typ)
		}
	}
	msg := map[string]any{"role": "assistant", "content": strings.Join(textParts, "")}
	if len(thinkingParts) > 0 {
		msg["reasoning_content"] = strings.Join(thinkingParts, "\n")
	}
	if len(toolCalls) > 0 {
		if msg["content"] == "" {
			msg["content"] = nil
		}
		msg["tool_calls"] = toolCalls
	}
	return []map[string]any{msg}, nil
}

func anthropicContentToText(raw json.RawMessage, system bool) (string, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", fmt.Errorf("content must be a string or content block array")
	}
	parts := make([]string, 0, len(blocks))
	for i, block := range blocks {
		typ, _ := block["type"].(string)
		if typ != "text" {
			if system {
				return "", fmt.Errorf("content[%d].type %q is not supported", i, typ)
			}
			continue
		}
		s, ok := block["text"].(string)
		if !ok {
			return "", fmt.Errorf("content[%d].text must be a string", i)
		}
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ""), nil
}

func anthropicToolUseInput(block map[string]any, index int) (map[string]any, error) {
	input, ok := block["input"]
	if !ok || input == nil {
		return map[string]any{}, nil
	}
	m, ok := input.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("content[%d].input must be an object", index)
	}
	return m, nil
}

func anthropicToolResultContentToChat(v any, isError bool, includeImages bool) (string, []map[string]any, error) {
	switch typed := v.(type) {
	case nil:
		if isError {
			return "Tool error: ", nil, nil
		}
		return "", nil, nil
	case string:
		if isError {
			return "Tool error: " + typed, nil, nil
		}
		return typed, nil, nil
	case []any:
		var sb strings.Builder
		var imageParts []map[string]any
		lastWasPlaceholder := false
		for i, part := range typed {
			m, ok := part.(map[string]any)
			if !ok {
				return "", nil, fmt.Errorf("tool_result content[%d] must be an object", i)
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "text":
				s, ok := m["text"].(string)
				if !ok {
					return "", nil, fmt.Errorf("tool_result content[%d].text must be a string", i)
				}
				if s != "" {
					if lastWasPlaceholder && !strings.HasPrefix(s, "\n") && sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(s)
					lastWasPlaceholder = false
				}
			case "image":
				if includeImages {
					imgPart, err := anthropicImageBlockToChatPart(m)
					if err != nil {
						return "", nil, fmt.Errorf("tool_result content[%d]: %w", i, err)
					}
					imageParts = append(imageParts, imgPart)
				} else {
					if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "\n") {
						sb.WriteByte('\n')
					}
					sb.WriteString(anthropicOmittedToolResultImagePlaceholder)
					lastWasPlaceholder = true
				}
			case "document", "file":
				return "", nil, fmt.Errorf("%s content is not supported", typ)
			default:
				return "", nil, fmt.Errorf("tool_result content[%d].type %q is not supported", i, typ)
			}
		}
		text := sb.String()
		if includeImages && len(imageParts) > 0 && text == "" {
			if len(imageParts) == 1 {
				text = "[Tool returned 1 image; attached in the following user message]"
			} else {
				text = fmt.Sprintf("[Tool returned %d images; attached in the following user message]", len(imageParts))
			}
		}
		if isError {
			text = "Tool error: " + text
		}
		return text, imageParts, nil
	default:
		return "", nil, fmt.Errorf("tool_result content must be a string or content block array")
	}
}

// anthropicUnsupportedToolTypeError refuses an Anthropic server tool: only
// client tools (no type, or "custom") translate to priced function tools.
func anthropicUnsupportedToolTypeError(index int, typ string) error {
	return &anthropicMessagesTranslationError{
		typ:     "invalid_request_error",
		code:    "unsupported_tool_type",
		message: fmt.Sprintf("tools[%d].type %q is not supported; only client tools (no type, or \"custom\") are supported", index, typ),
		param:   fmt.Sprintf("tools[%d].type", index),
	}
}

func anthropicToolsToChatTools(tools []map[string]any) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(tools))
	for i, tool := range tools {
		if typ, _ := tool["type"].(string); typ != "" && typ != "custom" {
			return nil, anthropicUnsupportedToolTypeError(i, typ)
		}
		name, _ := tool["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("tools[%d].name is required", i)
		}
		fn := map[string]any{"name": name}
		if desc, ok := tool["description"]; ok {
			fn["description"] = desc
		}
		if schema, ok := tool["input_schema"]; ok && schema != nil {
			fn["parameters"] = schema
		} else {
			fn["parameters"] = map[string]any{"type": "object"}
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, nil
}

func anthropicToolChoiceToChatToolChoice(choice any) (any, *bool, error) {
	m, ok := choice.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("tool_choice must be an object")
	}
	var parallelToolCalls *bool
	if disableParallel, ok := m["disable_parallel_tool_use"].(bool); ok {
		v := !disableParallel
		parallelToolCalls = &v
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "", "auto":
		return "auto", parallelToolCalls, nil
	case "any":
		return "required", parallelToolCalls, nil
	case "none":
		return "none", parallelToolCalls, nil
	case "tool":
		name, _ := m["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, nil, fmt.Errorf("tool_choice.name is required")
		}
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}, parallelToolCalls, nil
	default:
		return nil, nil, fmt.Errorf("tool_choice.type %q is not supported", typ)
	}
}

func (a *anthropicMessagesAdapter) translateNonStreamingResponse(body []byte) ([]byte, error) {
	if anthropicRawHasDuplicateKeys(body) {
		return nil, fmt.Errorf("provider response contains duplicate keys")
	}
	if err := anthropicValidateNonStreamingProviderRaw(body); err != nil {
		return nil, err
	}
	var chat struct {
		ID      string     `json:"id"`
		Model   string     `json:"model"`
		Usage   tokenUsage `json:"usage"`
		Error   any        `json:"error"`
		Choices []struct {
			Message struct {
				Content            any             `json:"content"`
				Refusal            string          `json:"refusal"`
				ReasoningContent   json.RawMessage `json:"reasoning_content"`
				Reasoning          json.RawMessage `json:"reasoning"`
				ReasoningSignature string          `json:"reasoning_signature"`
				ReasoningDetails   json.RawMessage `json:"reasoning_details"`
				ThinkingBlocks     json.RawMessage `json:"thinking_blocks"`
				ToolCalls          []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string  `json:"finish_reason"`
			StopSequence *string `json:"stop_sequence"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &chat); err != nil {
		return nil, err
	}
	if chat.Error != nil {
		return nil, fmt.Errorf("provider response contained error")
	}
	if len(chat.Choices) != 1 {
		return nil, fmt.Errorf("provider response must contain exactly one choice")
	}
	if chat.ID != "" {
		a.messageID = anthropicMessageIDFromChatID(chat.ID, a.requestID)
	}
	model := firstNonEmpty(chat.Model, a.model)
	content := []map[string]any{}
	choice := chat.Choices[0]
	hasToolCalls := len(choice.Message.ToolCalls) > 0
	if choice.FinishReason == "tool_calls" && !hasToolCalls {
		return nil, fmt.Errorf("finish_reason %q requires at least one tool call", choice.FinishReason)
	}
	finishReason := choice.FinishReason
	stopSequence := choice.StopSequence
	stopReason, err := anthropicStopReasonStrict(finishReason, hasToolCalls)
	if err != nil {
		return nil, err
	}
	if a.thinkingRequested {
		var structuredThinking []map[string]any
		signature := ""
		if a.structuredThinkingAllowed {
			structuredThinking = anthropicStructuredThinkingBlocksFromRaw(choice.Message.ThinkingBlocks, choice.Message.ReasoningDetails)
			signature = choice.Message.ReasoningSignature
		}
		if len(structuredThinking) > 0 {
			content = append(content, structuredThinking...)
		} else if reasoning := firstNonEmpty(extractReasoningText(choice.Message.ReasoningContent), extractReasoningText(choice.Message.Reasoning)); reasoning != "" {
			content = append(content, map[string]any{"type": "thinking", "thinking": reasoning, "signature": signature})
		}
	}
	if text, err := anthropicResponseContentToText(choice.Message.Content); err != nil {
		return nil, err
	} else {
		text = anthropicStripThinkBlocks(text)
		if finishReason == "stop_sequence" && stopSequence != nil {
			text, _ = anthropicTrimStopSequenceSuffix(text, *stopSequence)
		} else if finishReason == "stop" {
			if visible, matched := anthropicTextWithoutMatchedStopSequence(text, a.stopSequences); matched != nil {
				text = visible
				stopSequence = matched
				finishReason = "stop_sequence"
				stopReason = "stop_sequence"
			}
		}
		if text != "" {
			content = append(content, map[string]any{"type": "text", "text": text})
		}
	}
	if refusal := strings.TrimSpace(choice.Message.Refusal); refusal != "" {
		if len(content) == 0 {
			content = append(content, map[string]any{"type": "text", "text": choice.Message.Refusal})
		}
		stopReason = "refusal"
	}
	seenToolIDs := map[string]struct{}{}
	for idx, tc := range choice.Message.ToolCalls {
		if tc.Type != "" && tc.Type != "function" {
			return nil, fmt.Errorf("tool call type %q is not supported", tc.Type)
		}
		if strings.TrimSpace(tc.Function.Name) == "" {
			return nil, fmt.Errorf("tool call function name is required")
		}
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			return nil, fmt.Errorf("tool call id is required")
		}
		if _, ok := seenToolIDs[id]; ok {
			return nil, fmt.Errorf("tool call id %q is duplicated", id)
		}
		seenToolIDs[id] = struct{}{}
		input := map[string]any{}
		if rawArgs := strings.TrimSpace(tc.Function.Arguments); rawArgs != "" {
			if choice.FinishReason == "length" &&
				idx == len(choice.Message.ToolCalls)-1 &&
				!json.Valid([]byte(rawArgs)) &&
				anthropicRawIsTruncatedJSONObjectNoDuplicate([]byte(rawArgs)) {
				// Output hit max_tokens mid-tool-call; drop only the incomplete
				// trailing tool_use block so stop_reason=max_tokens reaches the caller.
				continue
			}
			if anthropicRawHasDuplicateKeys([]byte(tc.Function.Arguments)) {
				return nil, fmt.Errorf("tool call arguments contain duplicate keys")
			}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
				return nil, err
			}
			if input == nil {
				input = map[string]any{}
			}
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    id,
			"name":  tc.Function.Name,
			"input": input,
		})
	}
	resp := map[string]any{
		"id":            a.effectiveMessageID(),
		"type":          "message",
		"role":          "assistant",
		"content":       content,
		"model":         model,
		"stop_reason":   stopReason,
		"stop_sequence": anthropicStopSequence(finishReason, stopSequence),
		"usage":         anthropicUsageFromChat(chat.Usage),
	}
	return json.Marshal(resp)
}

func (a *anthropicMessagesAdapter) handleChatStreamLine(line string) {
	trimmed := strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(trimmed) == "" || a.streamInvalid != nil {
		return
	}
	data, ok := sseDataValue(trimmed)
	if !ok {
		return
	}
	if data == "[DONE]" {
		if err := a.validateStreamComplete(); err != nil {
			slog.Warn("anthropic stream rejected incomplete stream at DONE", "request_id", a.requestID, "error", err)
			a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
			return
		}
		a.emitMessageStop()
		return
	}
	if a.streamDone {
		return
	}
	if typ, code, msg, retryable, ok := anthropicStandaloneStreamErrorFromOpenAIData(data); ok {
		if code == "context_exceeds_capacity" {
			code = "context_length_exceeded"
			typ = "invalid_request_error"
		}
		// A failed guaranteed selection and a turn whose tool calls were all
		// dropped are not answers: the error ends the stream, with no
		// end_turn message_stop after it.
		if a.guaranteedToolSelection || code == toolCallsDroppedCode {
			if code != toolCallsDroppedCode {
				a.poisoned = true
				poisonDedupeCapture(a.dst)
				a.streamOutcome = "invalid_provider_response"
			}
			a.emitSSE("error", map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg, "code": code, "retryable": retryable}})
			a.streamDone = true
			a.flush()
			return
		}
		if anthropicTerminalErrorCodeIsLengthTruncation(code) {
			a.finishReason = anthropicFinishReasonFromTerminalErrorCode(code)
			a.streamOutcome = anthropicStreamOutcomeFromTerminalErrorCode(code)
			a.terminalStopReason = anthropicStopReason(a.finishReason, false)
			a.emitTerminalMessageStop()
			return
		}
		a.poisoned = true
		poisonDedupeCapture(a.dst)
		a.emitSSE("error", map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg, "code": code, "retryable": retryable}})
		a.finishReason = anthropicFinishReasonFromTerminalErrorCode(code)
		a.streamOutcome = anthropicStreamOutcomeFromTerminalErrorCode(code)
		a.terminalStopReason = anthropicStopReason(a.finishReason, false)
		a.emitTerminalMessageStop()
		return
	}
	if anthropicRawHasDuplicateKeys([]byte(data)) {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if err := anthropicValidateStreamProviderRaw([]byte(data)); err != nil {
		slog.Warn("anthropic stream rejected provider chunk", "request_id", a.requestID, "error", err)
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	var chunk struct {
		ID      any             `json:"id"`
		Model   any             `json:"model"`
		Usage   json.RawMessage `json:"usage"`
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Delta        map[string]any `json:"delta"`
			FinishReason any            `json:"finish_reason"`
			StopSequence *string        `json:"stop_sequence"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if id := anthropicStringFromAny(chunk.ID); id != "" && a.messageID == "" {
		a.messageID = anthropicMessageIDFromChatID(id, a.requestID)
	}
	if model := anthropicStringFromAny(chunk.Model); model != "" {
		a.model = model
	}
	if len(bytes.TrimSpace(chunk.Error)) > 0 && !anthropicRawIsNull(chunk.Error) {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if len(bytes.TrimSpace(chunk.Usage)) > 0 && !anthropicRawIsNull(chunk.Usage) {
		var usage tokenUsage
		if err := json.Unmarshal(chunk.Usage, &usage); err == nil {
			mapped := anthropicUsageFromChat(usage)
			a.streamUsage = &mapped
		}
	}
	if len(chunk.Choices) == 0 {
		if len(bytes.TrimSpace(chunk.Usage)) == 0 || anthropicRawIsNull(chunk.Usage) {
			a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		}
		return
	}
	if len(chunk.Choices) != 1 {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	delta := chunk.Choices[0].Delta
	if a.finished && anthropicDeltaHasMeaningfulContent(delta) {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if _, ok := delta["function_call"]; ok {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if a.thinkingRequested {
		handledStructured := false
		if a.structuredThinkingAllowed {
			if sig := anthropicStringFromAny(delta["reasoning_signature"]); sig != "" {
				a.appendThinkingSignature(sig)
			}
			handledStructured = a.emitStructuredThinkingDeltas(delta["thinking_blocks"], delta["reasoning_details"])
		}
		if !handledStructured {
			reasoning := firstNonEmpty(extractReasoningTextFromAny(delta["reasoning_content"]), extractReasoningTextFromAny(delta["reasoning"]))
			if reasoning != "" {
				a.emitThinkingDelta(reasoning)
			}
		}
	}
	if text := a.filterThinkContent(anthropicStringFromAny(delta["content"])); text != "" {
		a.emitTextDelta(text)
	}
	if refusal := anthropicStringFromAny(delta["refusal"]); strings.TrimSpace(refusal) != "" {
		a.streamRefusal = true
		if text := a.filterThinkContent(refusal); text != "" {
			a.emitTextDelta(text)
		}
	}
	toolDeltas, err := anthropicToolCallDeltasFromAny(delta["tool_calls"])
	if err != nil {
		slog.Warn("anthropic stream rejected malformed tool-call delta", "request_id", a.requestID, "error", err)
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	for _, tc := range toolDeltas {
		a.emitToolCallDelta(tc.index, tc.id, tc.name, tc.arguments)
	}
	if finish := strings.TrimSpace(anthropicStringFromAny(chunk.Choices[0].FinishReason)); finish != "" {
		if _, err := anthropicStopReasonStrict(finish, a.hasStreamToolUse()); err != nil {
			slog.Warn("anthropic stream rejected unsupported finish_reason", "request_id", a.requestID, "error", err)
			a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
			return
		}
		if a.finished && finish != a.finishReason {
			a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
			return
		}
		if !a.finished {
			a.finishReason = finish
			if a.streamRefusal {
				a.terminalStopReason = "refusal"
			}
			if chunk.Choices[0].StopSequence != nil {
				a.stopSequence = chunk.Choices[0].StopSequence
			}
			a.finished = true
		}
	}
	a.flush()
}

func (a *anthropicMessagesAdapter) hasStreamToolUse() bool {
	for _, tc := range a.toolCalls {
		if tc != nil {
			return true
		}
	}
	return false
}

func (a *anthropicMessagesAdapter) emitTextDelta(text string) {
	if text == "" || a.streamDone {
		return
	}
	if a.maxStopSequenceLen > 0 {
		a.streamTextTail += text
		a.flushStreamTextTail(false)
		return
	}
	a.emitRawTextDelta(text)
}

// emitThinkingDelta streams provider reasoning as a thinking block, which
// always precedes the text and tool_use blocks of the turn.
func (a *anthropicMessagesAdapter) emitThinkingDelta(text string) {
	if text == "" || a.streamDone || a.textOpen || a.hasStreamToolUse() {
		return
	}
	if !a.thinkingOpen {
		a.emitSSE("content_block_start", map[string]any{
			"type": "content_block_start", "index": a.contentIndex,
			"content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""},
		})
		a.thinkingOpen = true
		a.emittedContentBlock = true
	}
	a.emitSSE("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": a.contentIndex,
		"delta": map[string]any{"type": "thinking_delta", "thinking": text},
	})
}

func (a *anthropicMessagesAdapter) emitRedactedThinkingBlock(data string) {
	if data == "" || a.streamDone || a.textOpen || a.hasStreamToolUse() {
		return
	}
	a.closeThinkingBlock()
	a.emitSSE("content_block_start", map[string]any{
		"type": "content_block_start", "index": a.contentIndex,
		"content_block": map[string]any{"type": "redacted_thinking", "data": data},
	})
	a.emittedContentBlock = true
	a.emitSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": a.contentIndex})
	a.contentIndex++
}

func (a *anthropicMessagesAdapter) emitStructuredThinkingDeltas(thinkingBlocksRaw, reasoningDetailsRaw any) bool {
	handled := false
	processItems := func(v any) {
		items, ok := v.([]any)
		if !ok {
			return
		}
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "thinking", "reasoning.text":
				text := firstNonEmpty(anthropicStringFromAny(m["thinking"]), anthropicStringFromAny(m["text"]))
				sig := anthropicStringFromAny(m["signature"])
				if text != "" {
					a.emitThinkingDelta(text)
					handled = true
				}
				if sig != "" {
					a.appendThinkingSignature(sig)
					handled = true
				}
			case "redacted_thinking", "reasoning.encrypted":
				if data := anthropicStringFromAny(m["data"]); data != "" {
					a.emitRedactedThinkingBlock(data)
					handled = true
				}
			}
		}
	}
	processItems(thinkingBlocksRaw)
	if !handled {
		processItems(reasoningDetailsRaw)
	}
	return handled
}

func (a *anthropicMessagesAdapter) closeThinkingBlock() {
	if !a.thinkingOpen {
		return
	}
	sig := a.thinkingSignature
	a.thinkingSignature = ""
	a.emitSSE("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": a.contentIndex,
		"delta": map[string]any{"type": "signature_delta", "signature": sig},
	})
	a.emitSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": a.contentIndex})
	a.thinkingOpen = false
	a.contentIndex++
}

func (a *anthropicMessagesAdapter) emitRawTextDelta(text string) {
	if text == "" || a.streamDone {
		return
	}
	a.closeThinkingBlock()
	a.closeToolBlocks()
	if !a.textOpen {
		a.emitSSE("content_block_start", map[string]any{
			"type": "content_block_start", "index": a.contentIndex,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		a.textOpen = true
		a.emittedContentBlock = true
	}
	a.emitSSE("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": a.contentIndex,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
}

func (a *anthropicMessagesAdapter) flushStreamTextTail(final bool) *string {
	if a.streamTextTail == "" {
		return nil
	}
	if final {
		text := a.streamTextTail
		a.streamTextTail = ""
		if a.finishReason == "stop_sequence" && a.stopSequence != nil && a.terminalStopReason == "" {
			visible, _ := anthropicTrimStopSequenceSuffix(text, *a.stopSequence)
			if visible != "" {
				a.emitRawTextDelta(visible)
			}
			return nil
		}
		if a.finishReason == "stop" && a.terminalStopReason == "" {
			visible, matched := anthropicTextWithoutMatchedStopSequence(text, a.stopSequences)
			if visible != "" {
				a.emitRawTextDelta(visible)
			}
			return matched
		}
		a.emitRawTextDelta(text)
		return nil
	}
	prefix, tail := anthropicSplitStopSequenceTail(a.streamTextTail, a.maxStopSequenceLen)
	if prefix != "" {
		a.emitRawTextDelta(prefix)
	}
	a.streamTextTail = tail
	return nil
}

func (a *anthropicMessagesAdapter) emitToolCallDelta(index int, id, name, arguments string) {
	if a.streamDone || a.streamInvalid != nil {
		return
	}
	a.flushStreamTextTail(true)
	a.closeThinkingBlock()
	if a.textOpen {
		a.closeTextBlock()
	}
	tc := a.toolCalls[index]
	if tc == nil {
		if id == "" {
			a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
			return
		}
		tc = &anthropicStreamToolCall{ID: id, Name: name, Index: -1, ProviderID: true}
		a.toolCalls[index] = tc
		a.toolOrder = append(a.toolOrder, index)
	}
	if tc.Closed {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if id != "" && id != tc.ID {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if name != "" && tc.Opened && name != tc.Name {
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	if name != "" {
		tc.Name = name
	}
	if !tc.Opened && strings.TrimSpace(tc.Name) == "" {
		tc.PendingArgument += arguments
		return
	}
	if !tc.Opened {
		a.openToolCallBlock(tc)
		if tc.PendingArgument != "" {
			a.emitToolCallArguments(tc, tc.PendingArgument)
			tc.PendingArgument = ""
		}
	}
	if arguments != "" {
		a.emitToolCallArguments(tc, arguments)
	}
}

func (a *anthropicMessagesAdapter) openToolCallBlock(tc *anthropicStreamToolCall) {
	tc.Opened = true
	tc.Index = a.contentIndex
	a.contentIndex++
	a.emittedContentBlock = true
	a.emitSSE("content_block_start", map[string]any{
		"type": "content_block_start", "index": tc.Index,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Name,
			"input": map[string]any{},
		},
	})
}

func (a *anthropicMessagesAdapter) emitToolCallArguments(tc *anthropicStreamToolCall, arguments string) {
	tc.Arguments += arguments
	a.emitSSE("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": tc.Index,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": arguments},
	})
}

func (a *anthropicMessagesAdapter) closeTextBlock() {
	a.emitSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": a.contentIndex})
	a.textOpen = false
	a.contentIndex++
}

func (a *anthropicMessagesAdapter) closeToolBlocks() {
	for _, index := range a.toolOrder {
		tc := a.toolCalls[index]
		if tc == nil || !tc.Opened || tc.Closed {
			continue
		}
		a.emitSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": tc.Index})
		tc.Closed = true
	}
}

func (a *anthropicMessagesAdapter) emitMessageStop() {
	if a.streamDone {
		return
	}
	if err := a.validateStreamComplete(); err != nil {
		slog.Warn("anthropic stream rejected incomplete stream at message_stop", "request_id", a.requestID, "error", err)
		a.emitInvalidProviderResponse("Service returned an invalid response. Please try again.")
		return
	}
	a.emitTerminalMessageStop()
}

func (a *anthropicMessagesAdapter) emitTerminalMessageStop() {
	if a.streamDone {
		return
	}
	if a.lineBuf.Len() > 0 {
		a.handleChatStreamLine(a.lineBuf.String())
		a.lineBuf.Reset()
		if a.streamDone || a.writeErr != nil {
			return
		}
	}
	if remainder := a.flushThinkRemainder(); remainder != "" {
		a.emitTextDelta(remainder)
	}
	if matched := a.flushStreamTextTail(true); matched != nil {
		a.finishReason = "stop_sequence"
		a.stopSequence = matched
	}
	a.closeThinkingBlock()
	if a.textOpen {
		a.closeTextBlock()
	}
	a.closeToolBlocks()
	usage := anthropicUsage{}
	if a.streamUsage != nil {
		usage = *a.streamUsage
	}
	toolCallCount := 0
	for _, tc := range a.toolCalls {
		if tc.Opened {
			toolCallCount++
		}
	}
	stopReason := a.terminalStopReason
	if stopReason == "" {
		stopReason = anthropicStopReason(a.finishReason, toolCallCount > 0)
	}
	a.emitSSE("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": anthropicStopSequence(a.finishReason, a.stopSequence),
		},
		"usage": usage,
	})
	a.emitSSE("message_stop", map[string]any{"type": "message_stop"})
	a.flush()
	a.streamDone = true
}

func (a *anthropicMessagesAdapter) validateStreamComplete() error {
	if a.streamInvalid != nil {
		return a.streamInvalid
	}
	if a.lineBuf.Len() > 0 {
		line := a.lineBuf.String()
		a.lineBuf.Reset()
		a.handleChatStreamLine(line)
		if a.streamInvalid != nil {
			return a.streamInvalid
		}
	}
	if strings.TrimSpace(a.finishReason) == "" {
		return fmt.Errorf("stream ended without finish_reason")
	}
	seenIDs := map[string]struct{}{}
	for idx, index := range a.toolOrder {
		tc := a.toolCalls[index]
		if tc == nil {
			continue
		}
		if !tc.ProviderID || strings.TrimSpace(tc.ID) == "" {
			return fmt.Errorf("stream ended with tool call missing id")
		}
		if _, ok := seenIDs[tc.ID]; ok {
			return fmt.Errorf("stream returned duplicate tool call id")
		}
		seenIDs[tc.ID] = struct{}{}
		if strings.TrimSpace(tc.Name) == "" {
			return fmt.Errorf("stream ended with incomplete tool call")
		}
		if trimmedArgs := strings.TrimSpace(tc.Arguments); trimmedArgs != "" {
			if a.finishReason == "length" && idx == len(a.toolOrder)-1 && !tc.Closed {
				if !anthropicRawIsTruncatedJSONObjectNoDuplicate([]byte(tc.Arguments)) {
					return fmt.Errorf("stream returned invalid truncated tool arguments")
				}
			} else if !anthropicRawIsSingleJSONObjectNoDuplicate([]byte(tc.Arguments)) {
				return fmt.Errorf("stream returned invalid tool arguments")
			}
		}
	}
	return nil
}

const anthropicTruncatedJSONMaxDepth = 128

func anthropicRawIsTruncatedJSONObjectNoDuplicate(raw []byte) bool {
	if json.Valid(raw) {
		return anthropicRawIsSingleJSONObjectNoDuplicate(raw)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return false
	}
	truncated, valid := anthropicTruncatedObjectValid(dec, 1)
	if !valid {
		return false
	}
	if !truncated {
		_, tailErr := dec.Token()
		return tailErr == io.EOF
	}
	return true
}

func anthropicJSONTruncatedAtEOF(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var syn *json.SyntaxError
	return errors.As(err, &syn) && strings.Contains(syn.Error(), "unexpected end of JSON input")
}

func anthropicTruncatedObjectValid(dec *json.Decoder, depth int) (truncated bool, ok bool) {
	if depth > anthropicTruncatedJSONMaxDepth {
		return false, false
	}
	keys := map[string]struct{}{}
	for {
		keyTok, err := dec.Token()
		if err != nil {
			return true, anthropicJSONTruncatedAtEOF(err)
		}
		if delim, isDelim := keyTok.(json.Delim); isDelim && delim == '}' {
			return false, true
		}
		key, isStr := keyTok.(string)
		if !isStr {
			return false, false
		}
		if _, dup := keys[key]; dup {
			return false, false
		}
		keys[key] = struct{}{}
		valTok, err := dec.Token()
		if err != nil {
			return true, anthropicJSONTruncatedAtEOF(err)
		}
		if delim, isDelim := valTok.(json.Delim); isDelim {
			var subTrunc, subOK bool
			switch delim {
			case '{':
				subTrunc, subOK = anthropicTruncatedObjectValid(dec, depth+1)
			case '[':
				subTrunc, subOK = anthropicTruncatedArrayValid(dec, depth+1)
			default:
				return false, false
			}
			if !subOK {
				return false, false
			}
			if subTrunc {
				return true, true
			}
		}
	}
}

func anthropicTruncatedArrayValid(dec *json.Decoder, depth int) (truncated bool, ok bool) {
	if depth > anthropicTruncatedJSONMaxDepth {
		return false, false
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return true, anthropicJSONTruncatedAtEOF(err)
		}
		if delim, isDelim := tok.(json.Delim); isDelim {
			if delim == ']' {
				return false, true
			}
			var subTrunc, subOK bool
			switch delim {
			case '{':
				subTrunc, subOK = anthropicTruncatedObjectValid(dec, depth+1)
			case '[':
				subTrunc, subOK = anthropicTruncatedArrayValid(dec, depth+1)
			default:
				return false, false
			}
			if !subOK {
				return false, false
			}
			if subTrunc {
				return true, true
			}
		}
	}
}

func anthropicDeltaHasMeaningfulContent(delta map[string]any) bool {
	for k, v := range delta {
		switch k {
		case "role":
			if v == nil {
				continue
			}
			if s, ok := v.(string); ok && (s == "" || s == "assistant") {
				continue
			}
			return true
		case "content", "refusal", "reasoning_content", "reasoning", "reasoning_signature":
			if v == nil {
				continue
			}
			if s, ok := v.(string); ok && s == "" {
				continue
			}
			return true
		case "tool_calls", "thinking_blocks", "reasoning_details":
			if v == nil {
				continue
			}
			if items, ok := v.([]any); ok && len(items) == 0 {
				continue
			}
			return true
		default:
			return true
		}
	}
	return false
}

func (a *anthropicMessagesAdapter) emitInvalidProviderResponse(message string) {
	if a.streamDone || a.streamInvalid != nil {
		return
	}
	a.poisoned = true
	poisonDedupeCapture(a.dst)
	if strings.TrimSpace(message) == "" {
		message = "Service returned an invalid response. Please try again."
	}
	a.streamInvalid = &anthropicMessagesTranslationError{typ: "api_error", code: "invalid_provider_response", message: message}
	a.finishReason = "stop"
	a.streamOutcome = "invalid_provider_response"
	a.terminalStopReason = "end_turn"
	a.emitSSE("error", map[string]any{"type": "error", "error": map[string]any{
		"type":      "api_error",
		"message":   message,
		"code":      "invalid_provider_response",
		"retryable": true,
	}})
	if a.guaranteedToolSelection {
		a.streamDone = true
		a.flush()
		return
	}
	a.emitTerminalMessageStop()
}

func (a *anthropicMessagesAdapter) hasStreamInvalid() bool {
	return a.streamInvalid != nil
}

func (a *anthropicMessagesAdapter) invalidMessage() string {
	if a.streamInvalid == nil {
		return ""
	}
	return a.streamInvalid.message
}

func (a *anthropicMessagesAdapter) settlementOutcome(defaultOutcome string) string {
	if a.streamOutcome != "" {
		return a.streamOutcome
	}
	return defaultOutcome
}

func (a *anthropicMessagesAdapter) emitSSE(event string, payload map[string]any) {
	if a.writeErr != nil {
		return
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	a.writeBytes([]byte("event: " + event + "\n"))
	a.writeBytes([]byte("data: "))
	a.writeBytes(b)
	a.writeBytes([]byte("\n\n"))
}

func (a *anthropicMessagesAdapter) flush() {
	if f, ok := a.dst.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *anthropicMessagesAdapter) writeBytes(p []byte) {
	if a.writeErr != nil || len(p) == 0 {
		return
	}
	_, a.writeErr = a.dst.Write(p)
	if a.writeErr == nil {
		a.dedupeCapture = append(a.dedupeCapture, p...)
	}
}

func (a *anthropicMessagesAdapter) effectiveMessageID() string {
	if a.messageID == "" {
		a.messageID = anthropicMessageIDFromChatID("", a.requestID)
	}
	return a.messageID
}

func anthropicStopReason(reason string, hasToolUse bool) string {
	if reason == "length" {
		return "max_tokens"
	}
	if reason == "tool_calls" || hasToolUse {
		return "tool_use"
	}
	switch reason {
	case "stop_sequence":
		return "stop_sequence"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

func anthropicStopReasonStrict(reason string, hasToolUse bool) (string, error) {
	switch reason {
	case "stop", "length", "stop_sequence", "content_filter":
		return anthropicStopReason(reason, hasToolUse), nil
	case "tool_calls":
		if !hasToolUse {
			return "", fmt.Errorf("finish_reason %q requires at least one tool call", reason)
		}
		return anthropicStopReason(reason, hasToolUse), nil
	default:
		return "", fmt.Errorf("finish_reason %q is not supported", reason)
	}
}

func anthropicStopSequence(finishReason string, matched *string) any {
	if finishReason != "stop_sequence" || matched == nil {
		return nil
	}
	return *matched
}

func anthropicNonEmptyStopSequences(sequences []string) []string {
	if len(sequences) == 0 {
		return nil
	}
	out := make([]string, 0, len(sequences))
	for _, sequence := range sequences {
		if sequence != "" {
			out = append(out, sequence)
		}
	}
	return out
}

func anthropicMaxStopSequenceLen(sequences []string) int {
	maxLen := 0
	for _, sequence := range sequences {
		if len(sequence) > maxLen {
			maxLen = len(sequence)
		}
	}
	return maxLen
}

func anthropicTextWithoutMatchedStopSequence(text string, sequences []string) (string, *string) {
	best := ""
	for _, sequence := range sequences {
		if sequence == "" {
			continue
		}
		if strings.HasSuffix(text, sequence) && len(sequence) > len(best) {
			best = sequence
		}
	}
	if best == "" {
		return text, nil
	}
	matched := best
	return text[:len(text)-len(best)], &matched
}

func anthropicTrimStopSequenceSuffix(text, sequence string) (string, bool) {
	if sequence == "" || !strings.HasSuffix(text, sequence) {
		return text, false
	}
	return text[:len(text)-len(sequence)], true
}

func anthropicSplitStopSequenceTail(text string, maxTailBytes int) (string, string) {
	if maxTailBytes <= 0 {
		return text, ""
	}
	if len(text) <= maxTailBytes {
		return "", text
	}
	cut := len(text) - maxTailBytes
	for cut > 0 && cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut], text[cut:]
}

func anthropicFinishReasonFromTerminalErrorCode(code string) string {
	if gatewayCleanLengthTruncationTerminalCode(code) {
		return "length"
	}
	return "stop"
}

func anthropicTerminalErrorCodeIsLengthTruncation(code string) bool {
	return gatewayCleanLengthTruncationTerminalCode(code)
}

func anthropicStreamOutcomeFromTerminalErrorCode(code string) string {
	if outcome := gatewayCleanLengthTruncationSettlementOutcome(code); outcome != "" {
		return outcome
	}
	switch code {
	case "stream_truncated":
		return code
	default:
		return "invalid_provider_response"
	}
}

func anthropicStripThinkBlocks(s string) string {
	if !strings.Contains(s, "<think>") {
		return s
	}
	s = thinkBlockRE.ReplaceAllString(s, "")
	if start := strings.LastIndex(s, "<think>"); start >= 0 {
		s = s[:start]
	}
	return s
}

func anthropicResponseContentToText(v any) (string, error) {
	switch typed := v.(type) {
	case nil:
		return "", nil
	case string:
		return typed, nil
	case []any:
		parts := make([]string, 0, len(typed))
		for i, part := range typed {
			if m, ok := part.(map[string]any); ok {
				if err := anthropicValidateProviderTextContentPart(m, i); err != nil {
					return "", err
				}
				s, ok := m["text"].(string)
				if !ok {
					return "", fmt.Errorf("content[%d].text must be a string", i)
				}
				parts = append(parts, s)
			} else if s, ok := part.(string); ok {
				parts = append(parts, s)
			} else {
				return "", fmt.Errorf("content[%d] is not supported", i)
			}
		}
		return strings.Join(parts, ""), nil
	default:
		return "", fmt.Errorf("message content shape is not supported")
	}
}

func anthropicValidateProviderTextContentPart(m map[string]any, index int) error {
	for key := range m {
		switch key {
		case "type", "text":
		default:
			return fmt.Errorf("content[%d].%s is not supported", index, key)
		}
	}
	typ, ok := m["type"].(string)
	if !ok || typ != "text" {
		if ok {
			return fmt.Errorf("content[%d].type %q is not supported", index, typ)
		}
		return fmt.Errorf("content[%d].type is required", index)
	}
	if _, ok := m["text"]; !ok {
		return fmt.Errorf("content[%d].text is required", index)
	}
	return nil
}

func anthropicStandaloneStreamErrorFromOpenAIData(data string) (string, string, string, bool, bool) {
	if terminalSSEErrorCode(data) == "" {
		return "", "", "", false, false
	}
	var frame struct {
		Error *struct {
			Message   string `json:"message"`
			Type      string `json:"type"`
			Code      string `json:"code"`
			Retryable *bool  `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &frame); err != nil || frame.Error == nil {
		return "", "", "", false, false
	}
	code, openAIType, msg, retryable := sanitizeStreamErrorFields(frame.Error.Code, frame.Error.Type, frame.Error.Message, frame.Error.Retryable)
	typ := anthropicErrorTypeFromOpenAI(openAIType, code)
	return typ, code, msg, retryable, true
}

func anthropicErrorFromOpenAIError(body []byte) (string, string, string, bool) {
	_, typ, code, msg, retryable := anthropicErrorFromUpstream(http.StatusBadRequest, body)
	return typ, code, msg, retryable
}

func anthropicErrorFromUpstream(status int, body []byte) (int, string, string, string, bool) {
	outStatus, sanitizedBody := sanitizeErrorEnvelopeWithOptions(status, body, sanitizeErrorOptions{
		AllowCoordExtras:      false,
		AllowUsage:            false,
		TrustGatewayCodes:     true,
		RemapAuthToBadGateway: false,
		PreserveAdapterFields: true,
	})
	var env struct {
		Error *struct {
			Message   string `json:"message"`
			Type      string `json:"type"`
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal(sanitizedBody, &env); err == nil && env.Error != nil {
		return outStatus, anthropicErrorTypeFromOpenAI(env.Error.Type, env.Error.Code), env.Error.Code, env.Error.Message, env.Error.Retryable
	}
	return outStatus, "api_error", "upstream_provider_error", "Service temporarily unavailable. Please try again shortly.", gatewayRetryable("upstream_provider_error")
}

func anthropicErrorTypeFromOpenAI(openAIType, code string) string {
	switch openAIType {
	case "authentication_error":
		return "authentication_error"
	case "permission_error":
		return "permission_error"
	case "invalid_request_error":
		return "invalid_request_error"
	case "not_found_error":
		return "not_found_error"
	case "rate_limit_exceeded", "rate_limit_error", "insufficient_quota", "insufficient_balance":
		return "rate_limit_error"
	case "overloaded_error", "service_unavailable":
		return "overloaded_error"
	}
	switch code {
	case "free_model_requires_subscription":
		return "permission_error"
	case "quota_exhausted", "provisional_quota_exceeded", "allowance_exhausted", "rate_limited", "routed_backend_busy", "wallet_session_rate_limited", "account_request_rate_exceeded", "account_concurrency_exceeded", "plan_slots_busy", "plan_slow_lane_paced", "demo_concurrency_exceeded", "free_model_daily_limit", "free_model_unavailable":
		return "rate_limit_error"
	case "no_provider_available", "routed_backend_unavailable", "provider_unavailable", "engine_unavailable", "overloaded_error", "unlimited_capacity_unavailable", "gateway_busy":
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func anthropicRawIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

type anthropicToolCallDelta struct {
	index     int
	id        string
	name      string
	arguments string
}

func anthropicToolCallDeltasFromAny(v any) ([]anthropicToolCallDelta, error) {
	if v == nil {
		return nil, nil
	}
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("malformed stream tool calls")
	}
	out := make([]anthropicToolCallDelta, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("malformed stream tool call")
		}
		if typ := anthropicStringFromAny(m["type"]); typ != "" && typ != "function" {
			return nil, fmt.Errorf("unsupported stream tool-call type")
		}
		index, ok := anthropicIntFromAny(m["index"])
		if !ok {
			return nil, fmt.Errorf("stream tool call missing index")
		}
		delta := anthropicToolCallDelta{index: index, id: anthropicStringFromAny(m["id"])}
		if rawFn, ok := m["function"]; ok && rawFn != nil {
			fn, ok := rawFn.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("malformed stream tool-call function")
			}
			delta.name = anthropicStringFromAny(fn["name"])
			delta.arguments = anthropicStringFromAny(fn["arguments"])
			if rawName, ok := fn["name"]; ok && rawName != nil && delta.name == "" {
				return nil, fmt.Errorf("malformed stream tool-call name")
			}
			if rawArgs, ok := fn["arguments"]; ok && rawArgs != nil {
				if _, ok := rawArgs.(string); !ok {
					return nil, fmt.Errorf("malformed stream tool-call arguments")
				}
			}
		}
		out = append(out, delta)
	}
	return out, nil
}

func anthropicStringFromAny(v any) string {
	s, _ := v.(string)
	return s
}

func anthropicIntFromAny(v any) (int, bool) {
	switch typed := v.(type) {
	case float64:
		i := int(typed)
		return i, typed == float64(i)
	case int:
		return typed, true
	default:
		return 0, false
	}
}

func anthropicRawHasDuplicateKeys(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 || anthropicRawIsNull(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	return anthropicValueHasDuplicateKeys(dec)
}

func anthropicRawIsSingleJSONObjectNoDuplicate(raw json.RawMessage) bool {
	if anthropicRawHasDuplicateKeys(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var v any
	if err := dec.Decode(&v); err != nil {
		return false
	}
	if _, ok := v.(map[string]any); !ok {
		return false
	}
	return dec.Decode(&v) == io.EOF
}

func anthropicValidateNonStreamingProviderRaw(raw json.RawMessage) error {
	root, err := anthropicRawObject(raw)
	if err != nil {
		return fmt.Errorf("provider response must be an object")
	}
	if choicesRaw, ok := root["choices"]; ok {
		var choices []json.RawMessage
		if err := json.Unmarshal(choicesRaw, &choices); err != nil {
			return fmt.Errorf("provider response choices must be an array")
		}
		if len(choices) != 1 {
			return fmt.Errorf("provider response must contain exactly one choice")
		}
		if err := anthropicValidateProviderChoiceRaw("provider response.choices[0]", choices[0], false); err != nil {
			return err
		}
	}
	return nil
}

func anthropicValidateStreamProviderRaw(raw json.RawMessage) error {
	root, err := anthropicRawObject(raw)
	if err != nil {
		return fmt.Errorf("malformed stream data")
	}
	if choicesRaw, ok := root["choices"]; ok {
		var choices []json.RawMessage
		if err := json.Unmarshal(choicesRaw, &choices); err != nil {
			return fmt.Errorf("malformed stream choices")
		}
		if len(choices) > 1 {
			return fmt.Errorf("multiple stream choices")
		}
		if len(choices) == 1 {
			if err := anthropicValidateProviderChoiceRaw("stream chunk.choices[0]", choices[0], true); err != nil {
				return err
			}
		}
	}
	return nil
}

func anthropicValidateProviderChoiceRaw(path string, raw json.RawMessage, streaming bool) error {
	choice, err := anthropicRawObject(raw)
	if err != nil {
		return fmt.Errorf("%s must be an object", path)
	}
	if streaming {
		if err := anthropicRejectUnknownKeys(choice, path, "index", "delta", "finish_reason", "stop_sequence", "logprobs"); err != nil {
			return err
		}
		if err := anthropicValidateProviderStopSequenceRaw(choice, path); err != nil {
			return err
		}
		if deltaRaw, ok := choice["delta"]; ok && !anthropicRawIsNull(deltaRaw) {
			delta, err := anthropicRawObject(deltaRaw)
			if err != nil {
				return fmt.Errorf("%s.delta must be an object", path)
			}
			if err := anthropicRejectUnknownKeys(delta, path+".delta", "role", "content", "refusal", "tool_calls", "reasoning_content", "reasoning", "reasoning_signature", "reasoning_details", "thinking_blocks"); err != nil {
				return err
			}
			if refusalRaw, ok := delta["refusal"]; ok && !anthropicRawIsNull(refusalRaw) {
				if err := anthropicValidateRawString(refusalRaw, path+".delta.refusal"); err != nil {
					return err
				}
			}
			if toolCallsRaw, ok := delta["tool_calls"]; ok {
				if err := anthropicValidateProviderToolCallsRaw(path+".delta.tool_calls", toolCallsRaw); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := anthropicRejectUnknownKeys(choice, path, "index", "message", "finish_reason", "stop_sequence", "logprobs"); err != nil {
		return err
	}
	if err := anthropicValidateProviderStopSequenceRaw(choice, path); err != nil {
		return err
	}
	if messageRaw, ok := choice["message"]; ok && !anthropicRawIsNull(messageRaw) {
		message, err := anthropicRawObject(messageRaw)
		if err != nil {
			return fmt.Errorf("%s.message must be an object", path)
		}
		if err := anthropicRejectUnknownKeys(message, path+".message", "role", "content", "refusal", "tool_calls", "reasoning_content", "reasoning", "reasoning_signature", "reasoning_details", "thinking_blocks"); err != nil {
			return err
		}
		if refusalRaw, ok := message["refusal"]; ok && !anthropicRawIsNull(refusalRaw) {
			if err := anthropicValidateRawString(refusalRaw, path+".message.refusal"); err != nil {
				return err
			}
		}
		if toolCallsRaw, ok := message["tool_calls"]; ok {
			if err := anthropicValidateProviderToolCallsRaw(path+".message.tool_calls", toolCallsRaw); err != nil {
				return err
			}
		}
	}
	return nil
}

func anthropicValidateProviderStopSequenceRaw(choice map[string]json.RawMessage, path string) error {
	if raw, ok := choice["stop_sequence"]; ok && !anthropicRawIsNull(raw) {
		if err := anthropicValidateRawString(raw, path+".stop_sequence"); err != nil {
			return err
		}
	}
	return nil
}

func anthropicValidateProviderToolCallsRaw(path string, raw json.RawMessage) error {
	var calls []json.RawMessage
	if err := json.Unmarshal(raw, &calls); err != nil {
		return fmt.Errorf("%s must be an array", path)
	}
	for i, callRaw := range calls {
		callPath := fmt.Sprintf("%s[%d]", path, i)
		call, err := anthropicRawObject(callRaw)
		if err != nil {
			return fmt.Errorf("%s must be an object", callPath)
		}
		if err := anthropicRejectUnknownKeys(call, callPath, "index", "id", "type", "function"); err != nil {
			return err
		}
		if fnRaw, ok := call["function"]; ok && !anthropicRawIsNull(fnRaw) {
			fn, err := anthropicRawObject(fnRaw)
			if err != nil {
				return fmt.Errorf("%s.function must be an object", callPath)
			}
			if err := anthropicRejectUnknownKeys(fn, callPath+".function", "name", "arguments"); err != nil {
				return err
			}
		}
	}
	return nil
}

func anthropicRawString(raw json.RawMessage, path string) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("%s must be a string", path)
	}
	return value, nil
}

func anthropicValidateRawString(raw json.RawMessage, path string) error {
	_, err := anthropicRawString(raw, path)
	return err
}

func anthropicValidateRawBool(raw json.RawMessage, path string) error {
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("%s must be a boolean", path)
	}
	return nil
}

func anthropicValidateRawInteger(raw json.RawMessage, path string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("%s must be an integer", path)
	}
	n, ok := value.(json.Number)
	if !ok {
		return fmt.Errorf("%s must be an integer", path)
	}
	if _, err := n.Int64(); err != nil {
		return fmt.Errorf("%s must be an integer", path)
	}
	return nil
}

func anthropicValidateRawNumber(raw json.RawMessage, path string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("%s must be a number", path)
	}
	if _, ok := value.(json.Number); !ok {
		return fmt.Errorf("%s must be a number", path)
	}
	return nil
}

func anthropicValidateRawStringArray(raw json.RawMessage, path string) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("%s must be an array of strings", path)
	}
	for i, item := range items {
		if err := anthropicValidateRawString(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

func anthropicRawObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("not an object")
	}
	return m, nil
}

func anthropicRejectUnknownKeys(m map[string]json.RawMessage, path string, allowed ...string) error {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allowedSet[key] = struct{}{}
	}
	for key := range m {
		if _, ok := allowedSet[key]; !ok {
			return fmt.Errorf("%s.%s is not supported", path, key)
		}
	}
	return nil
}

func anthropicValueHasDuplicateKeys(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	switch delim := tok.(type) {
	case json.Delim:
		switch delim {
		case '{':
			keys := map[string]struct{}{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return false
				}
				key, ok := keyTok.(string)
				if !ok {
					return false
				}
				if _, dup := keys[key]; dup {
					return true
				}
				keys[key] = struct{}{}
				if anthropicValueHasDuplicateKeys(dec) {
					return true
				}
			}
			_, _ = dec.Token()
		case '[':
			for dec.More() {
				if anthropicValueHasDuplicateKeys(dec) {
					return true
				}
			}
			_, _ = dec.Token()
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func anthropicMessageIDFromChatID(chatID, requestID string) string {
	source := firstNonEmpty(chatID, requestID)
	return "msg_" + anthropicIDSuffix(source)
}

func anthropicIDSuffix(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "generated"
	}
	if len(out) > 48 {
		return out[len(out)-48:]
	}
	return out
}

// anthropicMetadataUserID returns metadata.user_id when it is a string the
// prompt_cache_key bound accepts, else "" (#2365).
func anthropicMetadataUserID(metadata json.RawMessage) string {
	var object map[string]json.RawMessage
	if len(bytes.TrimSpace(metadata)) == 0 || json.Unmarshal(metadata, &object) != nil {
		return ""
	}
	return promptCacheKeyString(object["user_id"])
}

func anthropicStructuredThinkingBlocksFromRaw(thinkingBlocksRaw, reasoningDetailsRaw json.RawMessage) []map[string]any {
	parse := func(raw json.RawMessage) []map[string]any {
		if len(bytes.TrimSpace(raw)) == 0 || anthropicRawIsNull(raw) {
			return nil
		}
		var items []map[string]any
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil
		}
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			typ, _ := item["type"].(string)
			switch typ {
			case "thinking", "reasoning.text":
				text := firstNonEmpty(anthropicStringFromAny(item["thinking"]), anthropicStringFromAny(item["text"]))
				sig := anthropicStringFromAny(item["signature"])
				if text != "" || sig != "" {
					out = append(out, map[string]any{
						"type":      "thinking",
						"thinking":  text,
						"signature": sig,
					})
				}
			case "redacted_thinking", "reasoning.encrypted":
				if data := anthropicStringFromAny(item["data"]); data != "" {
					out = append(out, map[string]any{
						"type": "redacted_thinking",
						"data": data,
					})
				}
			}
		}
		return out
	}
	if blocks := parse(thinkingBlocksRaw); len(blocks) > 0 {
		return blocks
	}
	return parse(reasoningDetailsRaw)
}

func cloneCacheControlMap(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	if typ, ok := m["type"].(string); ok && typ != "" {
		out["type"] = typ
	}
	// ttl is not forwarded: every breakpoint uses the upstream default
	// (5 minutes). Longer-lived cache writes cost a higher input multiplier
	// upstream that routed billing does not price, so a buyer's "1h" is
	// served as the default TTL.
	if len(out) == 0 {
		return nil
	}
	return out
}

// extractAnthropicNativeHints captures validated cache_control breakpoints and
// assistant thinking/redacted_thinking blocks (with signatures) indexed by the
// translated chat messages/tools arrays. It returns nil when no native hints
// were present.
func extractAnthropicNativeHints(systemRaw json.RawMessage, tools []map[string]any, messages []anthropicInputMessage, systemMsgCount int) *anthropicNativeHints {
	return extractAnthropicNativeHintsWithOptions(systemRaw, tools, messages, systemMsgCount, true)
}

func extractAnthropicNativeHintsWithOptions(systemRaw json.RawMessage, tools []map[string]any, messages []anthropicInputMessage, systemMsgCount int, includeToolImages bool) *anthropicNativeHints {
	hints := &anthropicNativeHints{}
	hasAny := false

	// 1. System blocks with cache_control.
	if len(bytes.TrimSpace(systemRaw)) > 0 && !anthropicRawIsNull(systemRaw) && systemMsgCount > 0 {
		var blocks []map[string]any
		if json.Unmarshal(systemRaw, &blocks) == nil {
			var sysBlocks []map[string]any
			sysHasCC := false
			for _, b := range blocks {
				if typ, _ := b["type"].(string); typ != "text" {
					continue
				}
				text, _ := b["text"].(string)
				cc := cloneCacheControlMap(b["cache_control"])
				if text == "" {
					cc = nil
				}
				if cc != nil {
					sysHasCC = true
				}
				if text == "" {
					continue
				}
				entry := map[string]any{"type": "text", "text": text}
				if cc != nil {
					entry["cache_control"] = cc
				}
				sysBlocks = append(sysBlocks, entry)
			}
			if sysHasCC && len(sysBlocks) > 0 {
				hints.systemBlocks = sysBlocks
				hasAny = true
			}
		}
	}

	// 2. Tool-level cache_control is never forwarded (tools precede the
	// per-credential cache scope in the upstream cache prefix).

	// 3. Message content blocks with cache_control and assistant thinking blocks.
	chatIdx := systemMsgCount
	for _, msg := range messages {
		role := strings.TrimSpace(msg.Role)
		var text string
		if json.Unmarshal(msg.Content, &text) == nil {
			chatIdx++
			continue
		}
		var blocks []map[string]any
		if json.Unmarshal(msg.Content, &blocks) != nil {
			chatIdx++
			continue
		}
		if role == "assistant" {
			var thinkingBlocks []map[string]any
			var textBlocks []map[string]any
			hasTextCC := false
			// Claude rejects a thinking block without a valid signature (or
			// redacted_thinking without data), e.g. one produced by a
			// non-Claude turn. Such a message keeps the reasoning_content
			// fallback and forwards no thinking blocks.
			unsignedThinking := false
			for _, b := range blocks {
				typ, _ := b["type"].(string)
				switch typ {
				case "thinking":
					tText, _ := b["thinking"].(string)
					sig, _ := b["signature"].(string)
					if strings.TrimSpace(sig) == "" {
						unsignedThinking = true
					}
					// cache_control is never forwarded on thinking blocks:
					// Claude rejects it there.
					tb := map[string]any{"type": "thinking", "thinking": tText, "signature": sig}
					thinkingBlocks = append(thinkingBlocks, tb)
				case "redacted_thinking":
					data, _ := b["data"].(string)
					if strings.TrimSpace(data) == "" {
						unsignedThinking = true
					}
					tb := map[string]any{"type": "redacted_thinking", "data": data}
					thinkingBlocks = append(thinkingBlocks, tb)
				case "text":
					s, _ := b["text"].(string)
					cc := cloneCacheControlMap(b["cache_control"])
					if s == "" {
						// Claude rejects cache_control on empty text.
						cc = nil
					}
					if cc != nil {
						hasTextCC = true
					}
					if s != "" || cc != nil {
						entry := map[string]any{"type": "text", "text": s}
						if cc != nil {
							entry["cache_control"] = cc
						}
						textBlocks = append(textBlocks, entry)
					}
				}
			}
			if len(thinkingBlocks) > 0 && !unsignedThinking {
				if hints.assistantThinkingBlocks == nil {
					hints.assistantThinkingBlocks = make(map[int][]map[string]any)
				}
				hints.assistantThinkingBlocks[chatIdx] = thinkingBlocks
				hasAny = true
			}
			if hasTextCC && len(textBlocks) > 0 {
				if hints.msgCacheControls == nil {
					hints.msgCacheControls = make(map[int]anthropicMessageCacheHint)
				}
				hints.msgCacheControls[chatIdx] = anthropicMessageCacheHint{blocks: textBlocks}
				hasAny = true
			}
			chatIdx++
			continue
		}

		// User message may expand into contiguous tool messages followed by a
		// single trailing user message (matching anthropicUserBlocksToChat).
		var pendingTextBlocks []map[string]any
		pendingHasText := false
		pendingHasCC := false
		pendingHasMedia := false
		for _, b := range blocks {
			typ, _ := b["type"].(string)
			switch typ {
			case "text":
				s, _ := b["text"].(string)
				cc := cloneCacheControlMap(b["cache_control"])
				if s != "" {
					pendingHasText = true
				} else {
					// Claude rejects cache_control on empty text.
					cc = nil
				}
				if cc != nil {
					pendingHasCC = true
				}
				if s != "" || cc != nil {
					entry := map[string]any{"type": "text", "text": s}
					if cc != nil {
						entry["cache_control"] = cc
					}
					pendingTextBlocks = append(pendingTextBlocks, entry)
				}
			case "image":
				pendingHasMedia = true
			case "tool_result":
				cc := cloneCacheControlMap(b["cache_control"])
				isError, _ := b["is_error"].(bool)
				textVal, imgParts, _ := anthropicToolResultContentToChat(b["content"], isError, includeToolImages)
				if cc != nil && textVal != "" {
					if hints.msgCacheControls == nil {
						hints.msgCacheControls = make(map[int]anthropicMessageCacheHint)
					}
					hints.msgCacheControls[chatIdx] = anthropicMessageCacheHint{
						blocks: []map[string]any{{"type": "text", "text": textVal, "cache_control": cc}},
					}
					hasAny = true
				}
				chatIdx++
				if len(imgParts) > 0 {
					pendingHasMedia = true
				}
			}
		}
		if pendingHasText || pendingHasMedia {
			if pendingHasCC && !pendingHasMedia && len(pendingTextBlocks) > 0 {
				if hints.msgCacheControls == nil {
					hints.msgCacheControls = make(map[int]anthropicMessageCacheHint)
				}
				hints.msgCacheControls[chatIdx] = anthropicMessageCacheHint{blocks: pendingTextBlocks}
				hasAny = true
			}
			chatIdx++
		}
	}

	if !hasAny {
		return nil
	}
	return hints
}

// applyAnthropicNativeHints attaches preserved cache_control markers and
// assistant thinking/redacted_thinking blocks onto a routed Claude payload.
// Must ONLY be called when targeting an Anthropic Claude model route.
// applyAnthropicNativeHints restores Anthropic-native request extensions on a
// payload bound for a Claude upstream.
//
// Prompt-cache isolation: Claude's explicit prompt cache is keyed on the exact
// prefix (tools, then system, then messages) across the whole upstream
// account, so prompt_cache_key does not separate credentials. cache_control is
// therefore forwarded only with a non-empty cacheSalt (derived per credential),
// which is placed as the first system block so every cacheable prefix differs
// per credential. Tool-level breakpoints are never forwarded: tools precede the
// salt, so a tools-only prefix would be shared. Without a salt every
// cache_control is removed.
func applyAnthropicNativeHints(out map[string]any, hints *anthropicNativeHints, cacheSalt string) {
	if hints == nil || out == nil {
		return
	}
	isolated := cacheSalt != ""
	usedCacheControl := false
	prepare := func(blocks []map[string]any) []map[string]any {
		if anthropicBlocksCarryCacheControl(blocks) {
			if isolated {
				usedCacheControl = true
				return blocks
			}
			return anthropicBlocksWithoutCacheControl(blocks)
		}
		return blocks
	}
	msgs, _ := out["messages"].([]map[string]any)
	if len(hints.systemBlocks) > 0 && len(msgs) > 0 && msgs[0]["role"] == "system" {
		msgs[0]["content"] = prepare(hints.systemBlocks)
	}
	for idx, hint := range hints.msgCacheControls {
		if idx >= 0 && idx < len(msgs) && len(hint.blocks) > 0 {
			msgs[idx]["content"] = prepare(hint.blocks)
		}
	}
	for idx, tb := range hints.assistantThinkingBlocks {
		if idx >= 0 && idx < len(msgs) && msgs[idx]["role"] == "assistant" && len(tb) > 0 {
			msgs[idx]["thinking_blocks"] = prepare(tb)
		}
	}
	if usedCacheControl {
		out["messages"] = prependAnthropicCacheSalt(msgs, cacheSalt)
	}
}

func anthropicBlocksCarryCacheControl(blocks []map[string]any) bool {
	for _, b := range blocks {
		if _, ok := b["cache_control"]; ok {
			return true
		}
	}
	return false
}

func anthropicBlocksWithoutCacheControl(blocks []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		c := make(map[string]any, len(b))
		for k, v := range b {
			if k != "cache_control" {
				c[k] = v
			}
		}
		out = append(out, c)
	}
	return out
}

// anthropicCacheSaltText is an inert, per-credential marker; it reveals
// nothing about the credential (a truncated hash of an HMAC-derived key).
func anthropicCacheSaltText(cacheSalt string) string {
	sum := sha256.Sum256([]byte("anthropic-cache-scope-v1\x00" + cacheSalt))
	return "[cache scope " + hex.EncodeToString(sum[:12]) + "]"
}

func prependAnthropicCacheSalt(msgs []map[string]any, cacheSalt string) []map[string]any {
	salt := map[string]any{"type": "text", "text": anthropicCacheSaltText(cacheSalt)}
	if len(msgs) > 0 && msgs[0]["role"] == "system" {
		switch c := msgs[0]["content"].(type) {
		case string:
			blocks := []map[string]any{salt}
			if c != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": c})
			}
			msgs[0]["content"] = blocks
			return msgs
		case []map[string]any:
			msgs[0]["content"] = append([]map[string]any{salt}, c...)
			return msgs
		case []any:
			msgs[0]["content"] = append([]any{salt}, c...)
			return msgs
		}
	}
	return append([]map[string]any{{"role": "system", "content": []map[string]any{salt}}}, msgs...)
}

// handleAnthropicCountTokens serves POST /v1/messages/count_tokens:
// authenticated, bounded body size, zero billing hold/charge, deterministic
// token estimate matching Anthropic's {"input_tokens": N} schema across
// system, messages, tools, and thinking blocks (#155).
func (s *Server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	setNoStoreHeaders(w.Header())
	w.Header().Add("Vary", "Authorization")
	w.Header().Add("Vary", "X-Api-Key")
	if strings.TrimSpace(r.Header.Get("X-Demo-Token")) != "" {
		w.Header().Add("Vary", "X-Demo-Token")
		writeAnthropicMessagesError(w, http.StatusUnauthorized, "authentication_error", "invalid_demo_token", "X-Demo-Token is not supported for /v1/messages/count_tokens")
		return
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+key)
		}
	}
	adapter := newAnthropicMessagesAdapter(w, requestID(r), s.now)
	ctx := context.WithValue(r.Context(), anthropicMessagesAdapterContextKey{}, adapter)
	r = r.WithContext(ctx)
	authn, ok := s.authenticateAny(adapter, r)
	if !ok {
		adapter.finish()
		return
	}
	if !authn.Demo && isResellerChildBearer(r.Context(), authn.BearerMeta) {
		r = r.WithContext(withResellerChildKey(r.Context()))
		keyID := ""
		if authn.Bearer != nil {
			keyID = authn.Bearer.KeyID
		}
		releaseChild, ok := s.admitResellerChildLimits(adapter, keyID, authn.BearerMeta)
		if !ok {
			adapter.finish()
			return
		}
		defer releaseChild()
	}
	tier, status, errType, errCode, errMsg := s.resolveRequestTrustTier(r, authn.Bearer)
	if errCode != "" {
		writeAnthropicMessagesError(w, status, errType, errCode, errMsg)
		return
	}
	r = r.WithContext(withTrustTier(r.Context(), tier))

	enc, encOK := parseContentEncoding(r.Header.Values("Content-Encoding"))
	isEHBP := len(r.Header.Values(ehbp.EncapsulatedKeyHeader)) > 0
	if (isEHBP || authn.WalletSession != nil) && (!encOK || enc != "identity") {
		drainOversizeRequestBody(w, r.Body, 0)
		writeAnthropicMessagesError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "request_content_encoding_unsupported", unsupportedIdentityContentEncodingMessage)
		return
	}
	if !encOK {
		drainOversizeRequestBody(w, r.Body, 0)
		writeAnthropicMessagesError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "request_content_encoding_unsupported", unsupportedPlaintextContentEncodingMessage)
		return
	}

	limit := s.policy().Limits.RequestBodyBytes
	if limit <= 0 {
		limit = 2 << 20
	}
	if r.ContentLength > limit {
		drainOversizeRequestBody(w, r.Body, 0)
		writeAnthropicMessagesError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	// count_tokens answers locally and has no admission phase, but its
	// upload gets the same ceiling as the same body sent to /v1/messages,
	// counted from this handler's start.
	bodyNotAfter := start.Add(s.policy().CoordinatorAdmissionTimeout() - inferenceBodyAdmissionReserve)
	body, err := s.readInferenceRequestBody(w, r, r.Body, limit, bodyNotAfter)
	if err != nil {
		writeAnthropicRequestBodyReadError(w, err)
		return
	}
	if int64(len(body)) > limit {
		drainOversizeRequestBody(w, r.Body, int64(len(body)))
		writeAnthropicMessagesError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if enc == "gzip" {
		accountID := ""
		if authn.Bearer != nil {
			accountID = authn.Bearer.AccountID
		}
		if !s.admitChatStart(adapter, r, accountID) {
			adapter.finish()
			return
		}
		releaseGzip, ok := s.acquireGzipDecodeSlot(accountID)
		if !ok {
			writeAnthropicMessagesError(w, http.StatusServiceUnavailable, "rate_limit_error", "routed_backend_busy", "Too many compressed requests in progress; retry shortly")
			return
		}
		defer releaseGzip()
		decoded, gErr := decodeGzipRequestBody(body, limit)
		if errors.Is(gErr, errRequestBodyTooLarge) {
			writeAnthropicMessagesError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		if gErr != nil {
			writeAnthropicMessagesError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid gzip request body")
			return
		}
		body = decoded
	}

	inputTokens, tErr := estimateAnthropicCountTokensForVision(body, s.anthropicModelSupportsVisionLocal(r))
	if tErr != nil {
		writeAnthropicMessagesErrorWithParam(w, http.StatusBadRequest, tErr.typ, tErr.code, tErr.message, tErr.param)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"input_tokens": inputTokens,
	})
}

func estimateAnthropicCountTokens(body []byte) (int64, *anthropicMessagesTranslationError) {
	return estimateAnthropicCountTokensForVision(body, nil)
}

func estimateAnthropicCountTokensForVision(body []byte, modelSupportsVision func([]string, bool) bool) (int64, *anthropicMessagesTranslationError) {
	// count_tokens accepts exactly the bodies /v1/messages accepts, except that
	// max_tokens is optional, by running the same translation on a throwaway
	// adapter. Duplicate keys are checked on the original bytes because the
	// max_tokens placeholder below re-encodes the top-level object.
	if anthropicRawHasDuplicateKeys(body) {
		return 0, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: "request body contains duplicate keys"}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return 0, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request_body", message: "Malformed JSON"}
	}
	if mt, ok := raw["max_tokens"]; ok {
		var n int64
		if json.Unmarshal(mt, &n) == nil && n < 0 {
			return 0, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: "max_tokens must be non-negative"}
		}
	}
	translateBody := body
	if _, ok := raw["max_tokens"]; !ok {
		raw["max_tokens"] = json.RawMessage("1")
		encoded, err := json.Marshal(raw)
		if err != nil {
			return 0, &anthropicMessagesTranslationError{typ: "invalid_request_error", code: "invalid_request", message: "Could not encode count_tokens payload"}
		}
		translateBody = encoded
	}
	throwaway := newAnthropicMessagesAdapter(nil, "", nil)
	throwaway.modelSupportsVision = modelSupportsVision
	payload, terr := throwaway.translateRequest(nil, translateBody)
	if terr != nil {
		return 0, terr
	}
	tokens := estimatePromptTokens(payload)
	// redacted_thinking data is opaque upstream state the translated payload
	// does not carry, but Claude upstreams still bill it as input.
	var req struct {
		Messages []anthropicInputMessage `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	var redactedBytes int64
	for _, msg := range req.Messages {
		var blocks []map[string]any
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if typ, _ := b["type"].(string); typ == "redacted_thinking" {
				if data, _ := b["data"].(string); data != "" {
					redactedBytes += int64(len(data))
				}
			}
		}
	}
	if redactedBytes > 0 {
		tokens += estimateTokensFromBytes(redactedBytes)
	}
	if tokens < 1 {
		tokens = 1
	}
	return tokens, nil
}
