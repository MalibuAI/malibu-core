package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-ehbp"
)

type responsesAdapterContextKey struct{}

type responsesTranslationError struct {
	code    string
	param   string
	message string
}

func (e responsesTranslationError) Error() string { return e.message }

type responsesAdapter struct {
	dst           http.ResponseWriter
	requestID     string
	now           func() time.Time
	runtimePolicy *RuntimePolicy

	model               string
	instructions        *string
	maxOutputTokens     *int64
	origMaxOutputTokens *int64
	stream              bool
	tools               []map[string]any
	toolChoice          any
	textFormat          any
	parallelToolCalls   bool
	// promptCacheKey partitions the auto-prefix conversation key; it is not
	// forwarded in the translated chat body.
	promptCacheKey string
	// customToolNames are Responses `custom` tools served as a function with
	// one string argument `input` (SPEC-006 §19, #2107 D9), or native custom
	// tools on routes supporting ChatCompletionCustomTool.
	customToolNames     map[string]bool
	supportsCustomTools func(string) bool

	status      int
	wroteHeader bool
	earlySSE    bool
	body        bytes.Buffer
	lineBuf     bytes.Buffer
	prepared    []byte
	finished    bool
	passthrough bool

	responseID     string
	messageID      string
	messageOut     int
	nextOut        int
	streamUsage    map[string]any
	finishReason   string
	streamOutcome  string
	streamTerminal bool
	text           strings.Builder
	textOpen       bool
	// Provider reasoning streams as a Responses `reasoning` item, closed
	// before the first message or call item of the turn.
	reasoning     strings.Builder
	reasoningID   string
	reasoningOut  int
	reasoningOpen bool
	reasoningDone []responsesOutputEntry
	seq           int64
	toolCalls     map[int]*responsesStreamToolCall
	writeErr      error

	captureArmed bool
	captureCap   int
	capture      []byte
	// captureHeld is what capture holds of dedupeCaptureBudget.
	captureHeld int64
	overflowed  bool
	poisoned    bool

	streamThinkFilter
}

// responsesOutputEntry is a finished output item and its output_index.
type responsesOutputEntry struct {
	index int
	item  map[string]any
}

type responsesStreamToolCall struct {
	ID        string
	CallID    string
	Name      string
	Output    int
	Arguments strings.Builder
	Opened    bool
	// NativeCustom indicates upstream streamed raw custom.input directly rather
	// than a JSON-wrapped function argument object {"input": ...}.
	Custom       bool
	NativeCustom bool
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values(ehbp.EncapsulatedKeyHeader)) > 0 {
		s.handleChatCompletions(w, r.WithContext(withEHBPEndpointFamily(r.Context(), "responses")))
		return
	}
	adapter := newResponsesAdapter(w, requestID(r), s.now)
	defer adapter.releaseDedupeCaptureBudget()
	adapter.supportsCustomTools = func(model string) bool {
		if base, _, ok := s.resolveReasoningModelAlias(r.Context(), model); ok {
			model = base
		}
		modelCfg, routed, err := s.willDispatchRouted(r.Context(), r, model)
		return err == nil && routed && modelCfg.Tools && modelCfg.EffectiveCustomTools()
	}
	ctx := context.WithValue(r.Context(), responsesAdapterContextKey{}, adapter)
	s.handleChatCompletions(adapter, r.WithContext(ctx))
	if r.Context().Err() == nil || adapter.status != 0 || adapter.body.Len() != 0 {
		adapter.finish()
	}
}

func newResponsesAdapter(dst http.ResponseWriter, requestID string, now func() time.Time) *responsesAdapter {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &responsesAdapter{
		dst:               dst,
		requestID:         requestID,
		now:               now,
		messageOut:        -1,
		toolCalls:         make(map[int]*responsesStreamToolCall),
		parallelToolCalls: true,
	}
}

func responsesAdapterFromContext(ctx context.Context) *responsesAdapter {
	adapter, _ := ctx.Value(responsesAdapterContextKey{}).(*responsesAdapter)
	return adapter
}

func (a *responsesAdapter) setEffectiveMaxOutputTokens(limit int64) {
	if a == nil || limit <= 0 {
		return
	}
	v := limit
	a.maxOutputTokens = &v
}

func (a *responsesAdapter) resetForFallbackAttempt() {
	if a == nil {
		return
	}
	a.maxOutputTokens = a.origMaxOutputTokens
}

func writeResponsesTranslationError(w http.ResponseWriter, status int, err *responsesTranslationError) {
	retryable := gatewayRetryable(err.code)
	setGatewayRetryAfter(w, status, err.code, retryable)
	param := any(nil)
	if err.param != "" {
		param = err.param
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message":   err.message,
			"type":      "invalid_request_error",
			"param":     param,
			"code":      err.code,
			"retryable": retryable,
		},
	})
}

func (a *responsesAdapter) Header() http.Header {
	return a.dst.Header()
}

func (a *responsesAdapter) WriteHeader(code int) {
	if a.earlySSE && a.stream && code == http.StatusOK {
		a.earlySSE = false
		a.emitResponsesSSE("response.created", map[string]any{
			"type":            "response.created",
			"response":        a.responseObject("in_progress", nil),
			"sequence_number": a.nextSeq(),
		})
		a.flush()
		return
	}
	if a.wroteHeader {
		return
	}
	a.status = code
	a.wroteHeader = true
	if a.passthrough {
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
		a.emitResponsesSSE("response.created", map[string]any{
			"type":            "response.created",
			"response":        a.responseObject("in_progress", nil),
			"sequence_number": a.nextSeq(),
		})
		a.flush()
	}
}

func (a *responsesAdapter) Write(p []byte) (int, error) {
	if !a.wroteHeader {
		a.WriteHeader(http.StatusOK)
	}
	if a.passthrough {
		return a.dst.Write(p)
	}
	if !a.stream || a.status != http.StatusOK {
		_, _ = a.body.Write(p)
		return len(p), nil
	}
	a.lineBuf.Write(p)
	for {
		line, err := a.lineBuf.ReadString('\n')
		if err != nil {
			a.lineBuf.WriteString(line)
			return len(p), nil
		}
		a.handleChatStreamLine(line)
		if a.writeErr != nil {
			return 0, a.writeErr
		}
	}
}

// writeSSEComment writes an SSE comment (a keepalive) to a live stream.
func (a *responsesAdapter) writeSSEComment(p []byte) error {
	if !a.stream || a.passthrough || a.status != http.StatusOK || a.streamTerminal || a.earlySSE {
		return nil
	}
	a.writeBytes(p)
	return a.writeErr
}

// startEarlySSEKeepalive flushes HTTP 200 OK with text/event-stream and a raw
// SSE comment keepalive before response.created.
func (a *responsesAdapter) startEarlySSEKeepalive() error {
	if !a.stream || a.passthrough || a.wroteHeader {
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
// before response.created.
func (a *responsesAdapter) writeRawSSEKeepalive() error {
	if !a.stream || a.passthrough || !a.earlySSE || a.streamTerminal {
		return nil
	}
	a.writeBytes([]byte(": keepalive\n\n"))
	a.flush()
	return a.writeErr
}

// writeEarlySSEError emits a valid Responses SSE response.failed error event
// when a gateway-owned refusal occurs after early HTTP 200 keepalive commit.
func (a *responsesAdapter) writeEarlySSEError(_ int, errType, code, msg string, paced *unlimitedPacedTiming) {
	if !a.stream || a.passthrough || a.streamTerminal {
		return
	}
	a.earlySSE = false
	a.poisoned = true
	poisonDedupeCapture(a.dst)
	if errType == "" {
		errType = "api_error"
	}
	if msg == "" {
		msg = "Request failed"
	}
	errorObject := map[string]any{
		"code":      code,
		"message":   msg,
		"type":      errType,
		"retryable": gatewayRetryable(code),
	}
	applyUnlimitedPacedSSEFields(errorObject, code, paced)
	response := a.responseObjectWith(a.effectiveResponseID(), a.now().Unix(), "failed", nil, a.streamUsage)
	response["error"] = errorObject
	a.emitResponsesSSE("response.failed", map[string]any{
		"type":            "response.failed",
		"response":        response,
		"sequence_number": a.nextSeq(),
	})
	a.writeBytes([]byte("data: [DONE]\n\n"))
	a.flush()
	a.streamTerminal = true
}

// markEarlySSEDisconnected marks the stream terminal on client disconnect
// during an early keepalive hold so finish() does not emit response.failed.
func (a *responsesAdapter) markEarlySSEDisconnected() {
	a.earlySSE = false
	a.poisoned = true
	poisonDedupeCapture(a.dst)
	a.streamTerminal = true
}

func (a *responsesAdapter) Flush() {
	if a.stream || a.passthrough {
		a.flush()
	}
}

func (a *responsesAdapter) Unwrap() http.ResponseWriter { return a.dst }

func (a *responsesAdapter) beginReplayPassthrough() {
	a.passthrough = true
	a.finished = true
}

func (a *responsesAdapter) endReplayPassthrough() {
	a.passthrough = false
	a.finished = false
}

func (a *responsesAdapter) dedupeCleanSSEError(code string) bool {
	return a.stream && gatewayCleanLengthTruncationTerminalCode(code)
}

func (a *responsesAdapter) finish() {
	if a.finished {
		return
	}
	a.finished = true
	if a.stream {
		if a.status != 0 && a.status != http.StatusOK {
			a.writeSanitizedError(a.status)
			return
		}
		a.drainPendingStreamLine()
		if a.status == http.StatusOK && !a.streamTerminal {
			// Normally handleChatCompletions already failed a truncated
			// stream (#2360); this covers any path that returns before it.
			if a.emitTruncatedStreamFailed() {
				return
			}
			a.emitStreamDone()
		}
		return
	}
	status := a.status
	if status == 0 {
		status = http.StatusOK
	}
	if status == http.StatusOK {
		body := a.prepared
		var err error
		if body == nil {
			body, err = a.translateNonStreamingResponse(a.body.Bytes())
		}
		if err != nil {
			a.dst.Header().Del(malibuTEEHeader)
			writeError(a.dst, http.StatusBadGateway, "api_error", "invalid_provider_response", "Service returned an invalid response. Please try again.")
			return
		}
		a.dst.Header().Set("Content-Type", "application/json")
		a.dst.WriteHeader(http.StatusOK)
		_, _ = a.writeFinalBytes(body)
		return
	}
	a.writeSanitizedError(status)
}

func (a *responsesAdapter) writeSanitizedError(status int) {
	outStatus, outBody := sanitizeErrorEnvelopeWithOptions(status, a.body.Bytes(), sanitizeErrorOptions{
		AllowCoordExtras:      true,
		AllowUsage:            true,
		TrustGatewayCodes:     true,
		RemapAuthToBadGateway: false,
		PreserveAdapterFields: true,
	})
	a.dst.Header().Del("Content-Length")
	setRetryAfterFromSanitizedError(a.dst, outStatus, outBody)
	a.dst.Header().Set("Content-Type", "application/json")
	a.dst.WriteHeader(outStatus)
	_, _ = a.writeFinalBytes(outBody)
}

func (a *responsesAdapter) prepareNonStreamingResponse(body []byte) error {
	translated, err := a.translateNonStreamingResponse(body)
	if err != nil {
		return err
	}
	a.prepared = translated
	return nil
}

func (a *responsesAdapter) translateRequest(body []byte) ([]byte, *responsesTranslationError) {
	if err := validateResponsesRequestFieldNames(body); err != nil {
		return nil, &responsesTranslationError{code: "invalid_request", message: err.Error()}
	}
	var req struct {
		Model              string           `json:"model"`
		Models             json.RawMessage  `json:"models"`
		Input              json.RawMessage  `json:"input"`
		Instructions       *string          `json:"instructions"`
		Tools              []map[string]any `json:"tools"`
		ToolChoice         any              `json:"tool_choice"`
		MaxOutputTokens    *int64           `json:"max_output_tokens"`
		Stream             bool             `json:"stream"`
		PreviousResponseID *string          `json:"previous_response_id"`
		Store              *bool            `json:"store"`
		Temperature        any              `json:"temperature"`
		TopP               any              `json:"top_p"`
		ResponseFormat     json.RawMessage  `json:"response_format"`
		Text               json.RawMessage  `json:"text"`
		Metadata           any              `json:"metadata"`
		User               any              `json:"user"`
		Reasoning          any              `json:"reasoning"`
		ParallelToolCalls  any              `json:"parallel_tool_calls"`
		Conversation       json.RawMessage  `json:"conversation"`
		Include            json.RawMessage  `json:"include"`
		Truncation         *string          `json:"truncation"`
		Background         *bool            `json:"background"`
		PromptCacheKey     json.RawMessage  `json:"prompt_cache_key"`
		Provider           json.RawMessage  `json:"provider"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, &responsesTranslationError{code: "invalid_request", message: "Malformed JSON"}
	}
	if !jsonRawIsEmptyValue(req.Provider) {
		return nil, &responsesTranslationError{code: "unsupported_parameter", param: "provider", message: providerFieldUnsupportedMessage}
	}
	candidates, candErr := extractChatModelCandidatesWithPolicy(req.Models, req.Model, a.runtimePolicy)
	if candErr != nil {
		return nil, &responsesTranslationError{code: "invalid_request", message: candErr.Error()}
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = candidates[0]
	}
	if len(bytes.TrimSpace(req.Input)) == 0 || bytes.Equal(bytes.TrimSpace(req.Input), []byte("null")) {
		return nil, &responsesTranslationError{code: "invalid_request", message: "input is required"}
	}
	if req.PreviousResponseID != nil && strings.TrimSpace(*req.PreviousResponseID) != "" {
		return nil, &responsesTranslationError{code: "unsupported_parameter", param: "previous_response_id", message: "previous_response_id is not supported; send the full input with store:false"}
	}
	if req.Store != nil && *req.Store {
		return nil, &responsesTranslationError{code: "unsupported_parameter", param: "store", message: "store:true is not supported; send the full input with store:false"}
	}
	if err := validateResponsesTools(req.Tools); err != nil {
		return nil, err
	}
	if err := validateResponsesControls(req.Conversation, req.Truncation, req.Background, req.ResponseFormat); err != nil {
		return nil, err
	}
	nativeCustom := a.supportsCustomTools != nil && a.supportsCustomTools(req.Model)
	textFormat, chatResponseFormat, textErr := responsesTextConfigToChatResponseFormat(req.Text)
	if textErr != nil {
		return nil, textErr
	}
	messages, inputErr := convertResponsesInputToChatMessages(req.Instructions, req.Input, nativeCustom)
	if inputErr != nil {
		return nil, &responsesTranslationError{code: "invalid_request", message: inputErr.Error()}
	}
	chat := map[string]any{
		"model":    req.Model,
		"messages": messages,
		"stream":   req.Stream,
	}
	if len(req.Models) > 0 {
		chat["models"] = req.Models
	}
	if req.MaxOutputTokens != nil {
		chat["max_tokens"] = *req.MaxOutputTokens
	}
	chatTools, toolsErr := convertResponsesToolsToChatTools(req.Tools, nativeCustom)
	if toolsErr != nil {
		return nil, toolsErr
	}
	a.customToolNames = responsesCustomToolNames(req.Tools)
	if unserved := responsesUnservedToolTypes(req.Tools); len(unserved) > 0 && a.dst != nil {
		a.dst.Header().Set("X-Malibu-Unserved-Tools", strings.Join(unserved, ","))
	}
	effort, reasoningErr := responsesValidateReasoningEffort(req.Reasoning)
	if reasoningErr != nil {
		return nil, reasoningErr
	}
	if effort != "" {
		chat["reasoning_effort"] = effort
	}
	if len(chatTools) > 0 {
		chat["tools"] = chatTools
	}
	if req.ToolChoice != nil {
		if choiceErr := validateResponsesCustomToolChoiceTypeMismatch(req.ToolChoice, req.Tools); choiceErr != nil {
			return nil, choiceErr
		}
		toolChoice, choiceErr := responsesToolChoiceToChatToolChoice(req.ToolChoice, chatTools)
		if choiceErr != nil {
			return nil, choiceErr
		}
		if toolChoice != nil {
			chat["tool_choice"] = toolChoice
		}
	}
	if len(chatResponseFormat) > 0 {
		chat["response_format"] = json.RawMessage(chatResponseFormat)
	}
	if parallelToolCalls, ok := req.ParallelToolCalls.(bool); ok {
		chat["parallel_tool_calls"] = parallelToolCalls
		a.parallelToolCalls = parallelToolCalls
	}
	if req.Temperature != nil {
		chat["temperature"] = req.Temperature
	}
	if req.TopP != nil {
		chat["top_p"] = req.TopP
	}
	if req.User != nil {
		chat["user"] = req.User
	}
	body, marshalErr := json.Marshal(chat)
	if marshalErr != nil {
		return nil, &responsesTranslationError{code: "invalid_request", message: "Could not encode translated request"}
	}
	a.model = req.Model
	a.promptCacheKey = promptCacheKeyString(req.PromptCacheKey)
	a.instructions = req.Instructions
	a.maxOutputTokens = req.MaxOutputTokens
	a.origMaxOutputTokens = req.MaxOutputTokens
	a.stream = req.Stream
	a.tools = responsesToolsEchoFromChatTools(chatTools)
	a.toolChoice = req.ToolChoice
	a.textFormat = textFormat
	return body, nil
}

func responsesInputToChatMessages(instructions *string, input json.RawMessage) ([]map[string]any, error) {
	return convertResponsesInputToChatMessages(instructions, input, false)
}

func convertResponsesInputToChatMessages(instructions *string, input json.RawMessage, nativeCustom bool) ([]map[string]any, error) {
	messages := make([]map[string]any, 0, 4)
	if instructions != nil && strings.TrimSpace(*instructions) != "" {
		messages = append(messages, map[string]any{"role": "system", "content": *instructions})
	}
	var text string
	if err := json.Unmarshal(input, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("input is required")
		}
		messages = append(messages, map[string]any{"role": "user", "content": text})
		return messages, nil
	}
	var items []map[string]any
	if err := json.Unmarshal(input, &items); err != nil {
		return nil, fmt.Errorf("input must be a string or array")
	}
	// A `reasoning` item belongs to the model turn that follows it: its text
	// becomes `reasoning_content` on the next assistant message, which the
	// chat templates of interleaved-thinking models render back.
	var pendingReasoning []string
	for _, item := range items {
		if itemType, _ := item["type"].(string); itemType == "reasoning" {
			if text := responsesReasoningItemText(item); text != "" {
				pendingReasoning = append(pendingReasoning, text)
			}
			continue
		}
		converted, ok, err := convertResponsesInputItemToChatMessage(item, nativeCustom)
		if err != nil {
			return nil, err
		}
		if ok {
			if converted["role"] == "assistant" {
				if len(pendingReasoning) > 0 {
					converted["reasoning_content"] = strings.Join(pendingReasoning, "\n")
				}
			}
			pendingReasoning = nil
			messages = append(messages, converted)
		}
	}
	if len(messages) == 0 || (len(messages) == 1 && messages[0]["role"] == "system") {
		return nil, fmt.Errorf("input produced no chat messages")
	}
	return messages, nil
}

func convertResponsesInputItemToChatMessage(item map[string]any, nativeCustom bool) (map[string]any, bool, error) {
	itemType, _ := item["type"].(string)
	switch itemType {
	case "input_image":
		part, err := responsesImagePartToChat(item)
		if err != nil {
			return nil, false, err
		}
		return map[string]any{"role": "user", "content": []map[string]any{part}}, true, nil
	case "input_file", "input_audio", "image_generation_call", "file_search_call", "web_search_call", "computer_call", "code_interpreter_call", "mcp_call",
		"local_shell_call", "local_shell_call_output", "computer_call_output", "item_reference":
		return nil, false, fmt.Errorf("%s input is not supported", itemType)
	case "reasoning":
		// Folded into the next assistant message by the caller.
		return nil, false, nil
	case "custom_tool_call_output":
		callID, _ := item["call_id"].(string)
		if callID == "" {
			callID, _ = item["id"].(string)
		}
		return map[string]any{"role": "tool", "tool_call_id": callID, "content": responsesContentToText(item["output"])}, true, nil
	case "custom_tool_call":
		name, _ := item["name"].(string)
		input, _ := item["input"].(string)
		callID, _ := item["call_id"].(string)
		if callID == "" {
			callID, _ = item["id"].(string)
		}
		if nativeCustom {
			return map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []map[string]any{{
					"id":   callID,
					"type": "custom",
					"custom": map[string]any{
						"name":  name,
						"input": input,
					},
				}},
			}, true, nil
		}
		args, err := json.Marshal(map[string]string{"input": input})
		if err != nil {
			return nil, false, fmt.Errorf("custom_tool_call input could not be encoded")
		}
		return map[string]any{
			"role":    "assistant",
			"content": nil,
			"tool_calls": []map[string]any{{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(args),
				},
			}},
		}, true, nil
	case "function_call_output":
		callID, _ := item["call_id"].(string)
		output := responsesContentToText(item["output"])
		if callID == "" {
			callID, _ = item["id"].(string)
		}
		return map[string]any{"role": "tool", "tool_call_id": callID, "content": output}, true, nil
	case "function_call":
		name, _ := item["name"].(string)
		args := responsesContentToText(item["arguments"])
		callID, _ := item["call_id"].(string)
		id, _ := item["id"].(string)
		toolCallID := callID
		if toolCallID == "" {
			toolCallID = id
		}
		return map[string]any{
			"role":    "assistant",
			"content": nil,
			"tool_calls": []map[string]any{{
				"id":   toolCallID,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": args,
				},
			}},
		}, true, nil
	}
	role, _ := item["role"].(string)
	if role == "" {
		if itemType == "message" {
			role = "user"
		} else if itemType != "" {
			return nil, false, fmt.Errorf("%s input is not supported", itemType)
		} else {
			return nil, false, nil
		}
	}
	if role == "developer" {
		role = "system"
	}
	if !responsesContentSupportedForRole(role, item["content"]) {
		return nil, false, fmt.Errorf("non-text content is not supported")
	}
	if role == "user" {
		if multimodal, ok := responsesContentToChatParts(item["content"]); ok {
			return map[string]any{"role": role, "content": multimodal}, true, nil
		}
	}
	content := responsesContentToText(item["content"])
	if content == "" && itemType != "message" {
		return nil, false, nil
	}
	return map[string]any{"role": role, "content": content}, true, nil
}

// responsesReasoningItemText is the plain text of a `reasoning` input item:
// its `reasoning_text`/`text` content parts, else its `summary_text` parts.
// `encrypted_content` is never read; it is opaque and not ours to decode.
func responsesReasoningItemText(item map[string]any) string {
	collect := func(v any, types ...string) string {
		parts, _ := v.([]any)
		texts := make([]string, 0, len(parts))
		for _, part := range parts {
			m, _ := part.(map[string]any)
			typ, _ := m["type"].(string)
			text, _ := m["text"].(string)
			if text == "" {
				continue
			}
			for _, want := range types {
				if typ == want {
					texts = append(texts, text)
					break
				}
			}
		}
		return strings.Join(texts, "\n")
	}
	if text := collect(item["content"], "reasoning_text", "text"); text != "" {
		return text
	}
	return collect(item["summary"], "summary_text")
}

func responsesContentSupported(v any) bool {
	return responsesContentSupportedForRole("user", v)
}

func responsesContentSupportedForRole(role string, v any) bool {
	if v == nil {
		return true
	}
	if _, ok := v.(string); ok {
		return true
	}
	parts, ok := v.([]any)
	if !ok {
		return false
	}
	for _, part := range parts {
		m, ok := part.(map[string]any)
		if !ok {
			return false
		}
		typ, ok := m["type"].(string)
		if !ok {
			return false
		}
		switch typ {
		case "input_text", "output_text", "text":
			if _, ok := m["image_url"]; ok {
				return false
			}
			if _, ok := m["input_image"]; ok {
				return false
			}
		case "input_image":
			if role != "user" {
				return false
			}
			if _, err := responsesImagePartToChat(m); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func responsesImagePartToChat(m map[string]any) (map[string]any, error) {
	var urlStr string
	switch raw := m["image_url"].(type) {
	case string:
		urlStr = strings.TrimSpace(raw)
	case map[string]any:
		if s, ok := raw["url"].(string); ok {
			urlStr = strings.TrimSpace(s)
		}
	}
	if urlStr == "" {
		return nil, fmt.Errorf("input_image.image_url is required")
	}
	validatedURL, err := validateRoutedImageURL(urlStr, true, nil)
	if err != nil {
		return nil, fmt.Errorf("input_image.image_url is invalid: %w", err)
	}
	imgObj := map[string]any{"url": validatedURL}
	if rawDetail, exists := m["detail"]; exists && rawDetail != nil {
		detail, ok := rawDetail.(string)
		if !ok {
			return nil, fmt.Errorf("input_image.detail must be a string")
		}
		switch strings.TrimSpace(detail) {
		case "auto", "low", "high":
			imgObj["detail"] = strings.TrimSpace(detail)
		default:
			return nil, fmt.Errorf("input_image.detail %q is invalid", detail)
		}
	}
	return map[string]any{"type": "image_url", "image_url": imgObj}, nil
}

func responsesContentToChatParts(v any) ([]map[string]any, bool) {
	parts, ok := v.([]any)
	if !ok {
		return nil, false
	}
	hasImage := false
	out := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		m, ok := part.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		switch typ {
		case "input_image":
			converted, err := responsesImagePartToChat(m)
			if err != nil {
				continue
			}
			hasImage = true
			out = append(out, converted)
		case "input_text", "output_text", "text":
			for _, key := range []string{"text", "input_text", "output_text"} {
				if s, ok := m[key].(string); ok {
					if s != "" {
						out = append(out, map[string]any{"type": "text", "text": s})
					}
					break
				}
			}
		}
	}
	if !hasImage {
		return nil, false
	}
	return out, true
}

func responsesContentToText(v any) string {
	switch typed := v.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []any:
		parts := make([]string, 0, len(typed))
		for _, part := range typed {
			if m, ok := part.(map[string]any); ok {
				for _, key := range []string{"text", "input_text", "output_text"} {
					if s, ok := m[key].(string); ok {
						parts = append(parts, s)
						break
					}
				}
			} else if s, ok := part.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "")
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

func validateResponsesTools(tools []map[string]any) *responsesTranslationError {
	// Responses clients may send hosted or namespace tool declarations that this
	// local Chat Completions provider cannot execute. Translation flattens usable
	// function tools and drops the rest instead of rejecting the whole turn.
	return nil
}

func validateResponsesControls(conversation json.RawMessage, truncation *string, background *bool, responseFormat json.RawMessage) *responsesTranslationError {
	if len(bytes.TrimSpace(responseFormat)) > 0 && !jsonRawIsNull(responseFormat) {
		return &responsesTranslationError{code: "unsupported_parameter", param: "response_format", message: "response_format is not supported on /v1/responses; use text.format"}
	}
	if len(bytes.TrimSpace(conversation)) > 0 && !jsonRawIsEmptyValue(conversation) {
		return &responsesTranslationError{code: "unsupported_parameter", param: "conversation", message: "conversation is not supported; send the full input with store:false"}
	}
	if background != nil && *background {
		return &responsesTranslationError{code: "unsupported_parameter", param: "background", message: "background:true is not supported"}
	}
	if truncation != nil && *truncation != "" && *truncation != "disabled" {
		return &responsesTranslationError{code: "unsupported_parameter", param: "truncation", message: "Only truncation:\"disabled\" is supported"}
	}
	return nil
}

func jsonRawIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func jsonRawIsEmptyValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return false
	}
	return jsonLikeEmpty(v)
}

func jsonLikeEmpty(v any) bool {
	if v == nil {
		return true
	}
	switch typed := v.(type) {
	case map[string]any:
		return len(typed) == 0
	case []any:
		return len(typed) == 0
	default:
		return false
	}
}

func responsesTextConfigToChatResponseFormat(raw json.RawMessage) (any, json.RawMessage, *responsesTranslationError) {
	format := map[string]any{"type": "text"}
	if len(bytes.TrimSpace(raw)) == 0 || jsonRawIsNull(raw) {
		return format, nil, nil
	}
	var rawTextObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawTextObj); err != nil || rawTextObj == nil {
		return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text", message: "text must be an object"}
	}
	for k, v := range rawTextObj {
		if k != "format" && k != "verbosity" {
			return nil, nil, &responsesTranslationError{code: "unsupported_parameter", param: "text." + k, message: fmt.Sprintf("text.%s is not supported", k)}
		}
		if k == "verbosity" && len(bytes.TrimSpace(v)) > 0 && !jsonRawIsNull(v) {
			var s string
			if json.Unmarshal(v, &s) != nil {
				return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.verbosity", message: "text.verbosity must be a string"}
			}
		}
	}
	var text struct {
		Format map[string]any `json:"format"`
	}
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format", message: "text.format must be an object"}
	}
	if text.Format == nil {
		return format, nil, nil
	}
	var typ string
	if rawType, ok := text.Format["type"]; ok && rawType != nil {
		s, ok := rawType.(string)
		if !ok {
			return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format.type", message: "text.format.type must be a string"}
		}
		typ = s
	}
	switch typ {
	case "", "text":
		for k := range text.Format {
			if k != "type" {
				return nil, nil, &responsesTranslationError{code: "unsupported_parameter", param: "text.format." + k, message: fmt.Sprintf("text.format.%s is not supported", k)}
			}
		}
		return map[string]any{"type": "text"}, nil, nil
	case "json_object":
		for k := range text.Format {
			if k != "type" {
				return nil, nil, &responsesTranslationError{code: "unsupported_parameter", param: "text.format." + k, message: fmt.Sprintf("text.format.%s is not supported for json_object", k)}
			}
		}
		chat, err := json.Marshal(map[string]any{"type": "json_object"})
		if err != nil {
			return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format", message: "Could not encode text.format"}
		}
		return cloneMap(text.Format), chat, nil
	case "json_schema":
		allowedKeys := map[string]bool{
			"type": true, "name": true, "description": true, "schema": true, "strict": true,
		}
		for k := range text.Format {
			if !allowedKeys[k] {
				return nil, nil, &responsesTranslationError{code: "unsupported_parameter", param: "text.format." + k, message: fmt.Sprintf("text.format.%s is not supported", k)}
			}
		}
		nameVal, hasName := text.Format["name"]
		name, ok := nameVal.(string)
		if !hasName || !ok || strings.TrimSpace(name) == "" {
			return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format.name", message: "text.format.name is required and must be a non-empty string"}
		}
		schemaVal, hasSchema := text.Format["schema"]
		schema, ok := schemaVal.(map[string]any)
		if !hasSchema || !ok || schema == nil {
			return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format.schema", message: "text.format.schema is required and must be an object"}
		}
		jsonSchema := map[string]any{
			"name":   name,
			"schema": schema,
		}
		if descVal, ok := text.Format["description"]; ok && descVal != nil {
			desc, ok := descVal.(string)
			if !ok {
				return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format.description", message: "text.format.description must be a string"}
			}
			jsonSchema["description"] = desc
		}
		if strictVal, ok := text.Format["strict"]; ok && strictVal != nil {
			strict, ok := strictVal.(bool)
			if !ok {
				return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format.strict", message: "text.format.strict must be a boolean"}
			}
			jsonSchema["strict"] = strict
		}
		chat, err := json.Marshal(map[string]any{"type": "json_schema", "json_schema": jsonSchema})
		if err != nil {
			return nil, nil, &responsesTranslationError{code: "invalid_request", param: "text.format", message: "Could not encode text.format"}
		}
		return cloneMap(text.Format), chat, nil
	default:
		return nil, nil, &responsesTranslationError{code: "unsupported_parameter", param: "text.format.type", message: fmt.Sprintf("text.format.type %q is not supported", typ)}
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func convertResponsesToolsToChatTools(tools []map[string]any, nativeCustom bool) ([]map[string]any, *responsesTranslationError) {
	out := make([]map[string]any, 0, len(tools))
	usedNames := make(map[string]struct{}, len(tools))
	var addFunction func(tool map[string]any) *responsesTranslationError
	addFunction = func(tool map[string]any) *responsesTranslationError {
		fn := map[string]any{}
		for _, key := range []string{"name", "description", "parameters", "strict"} {
			if value, ok := tool[key]; ok {
				fn[key] = value
			}
		}
		name, _ := fn["name"].(string)
		if name != "" {
			if _, exists := usedNames[name]; exists {
				return &responsesTranslationError{code: "unsupported_parameter", param: "tools", message: fmt.Sprintf("tools contains multiple functions named %q after flattening", name)}
			}
			usedNames[name] = struct{}{}
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
		return nil
	}
	addCustom := func(tool map[string]any) *responsesTranslationError {
		name, _ := tool["name"].(string)
		if strings.TrimSpace(name) == "" {
			return &responsesTranslationError{code: "invalid_request", param: "tools", message: "custom tool name is required"}
		}
		var desc string
		if rawDesc, hasDesc := tool["description"]; hasDesc && rawDesc != nil {
			var ok bool
			desc, ok = rawDesc.(string)
			if !ok {
				return &responsesTranslationError{code: "invalid_request", param: "tools", message: "custom tool description must be a string"}
			}
		}
		var cleanFmt map[string]any
		if rawFmt, hasFmt := tool["format"]; hasFmt && rawFmt != nil {
			var err error
			cleanFmt, err = normalizeAndValidateCustomToolFormat(rawFmt)
			if err != nil {
				return &responsesTranslationError{code: "invalid_request", param: "tools", message: err.Error()}
			}
		}
		if !nativeCustom {
			return addFunction(responsesCustomToolAsFunction(tool))
		}
		if _, exists := usedNames[name]; exists {
			return &responsesTranslationError{code: "unsupported_parameter", param: "tools", message: fmt.Sprintf("tools contains multiple tools named %q", name)}
		}
		usedNames[name] = struct{}{}
		custom := map[string]any{"name": name}
		if desc != "" {
			custom["description"] = desc
		}
		if cleanFmt != nil {
			custom["format"] = cleanFmt
		}
		out = append(out, map[string]any{"type": "custom", "custom": custom})
		return nil
	}
	for _, tool := range tools {
		switch typ, _ := tool["type"].(string); typ {
		case "function":
			if err := addFunction(tool); err != nil {
				return nil, err
			}
		case "custom":
			if err := addCustom(tool); err != nil {
				return nil, err
			}
		case "namespace":
			for _, nested := range responsesNestedTools(tool["tools"]) {
				switch nestedType, _ := nested["type"].(string); nestedType {
				case "function":
					if err := addFunction(nested); err != nil {
						return nil, err
					}
				case "custom":
					if err := addCustom(nested); err != nil {
						return nil, err
					}
				case "local_shell":
					return nil, responsesUnservableToolError(nestedType)
				}
			}
		case "local_shell":
			// A client-executed tool whose call shape the model cannot be
			// given as a function: refused, never dropped.
			return nil, responsesUnservableToolError(typ)
		default:
			// OpenAI-hosted tools (web_search, file_search, code_interpreter,
			// image_generation, mcp, computer_use, ...) run on OpenAI's
			// servers. They are not offered to the model; the adapter names
			// them in X-Malibu-Unserved-Tools (responsesUnservedToolTypes).
		}
	}
	return out, nil
}

// responsesUnservedToolTypes lists the hosted tool types the gateway does not
// offer to the model, for the X-Malibu-Unserved-Tools response header.
func responsesUnservedToolTypes(tools []map[string]any) []string {
	seen := map[string]bool{}
	var out []string
	for _, tool := range tools {
		typ, _ := tool["type"].(string)
		switch typ {
		case "function", "custom", "namespace", "local_shell":
			continue
		}
		if typ == "" || seen[typ] || len(typ) > 64 {
			continue
		}
		valid := true
		for _, r := range typ {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
				valid = false
				break
			}
		}
		if valid {
			seen[typ] = true
			out = append(out, typ)
		}
	}
	return out
}

func responsesUnservableToolError(typ string) *responsesTranslationError {
	if typ == "" {
		typ = "(missing type)"
	}
	return &responsesTranslationError{
		code:    "unsupported_tool_type",
		param:   "tools",
		message: fmt.Sprintf("tool type %q cannot be served by this gateway; declare it as a function or custom tool", typ),
	}
}

// responsesCustomToolMaxGrammarBytes bounds the grammar text a custom tool's
// description carries to the model.
const responsesCustomToolMaxGrammarBytes = 16 * 1024

// responsesCustomToolAsFunction serves a freeform `custom` tool as a function
// with one string argument `input`. A declared grammar cannot be enforced; it
// is shown to the model in the description.
func responsesCustomToolAsFunction(tool map[string]any) map[string]any {
	description, _ := tool["description"].(string)
	if format, ok := tool["format"].(map[string]any); ok {
		syntax, _ := format["syntax"].(string)
		definition, _ := format["definition"].(string)
		if definition == "" {
			if nested, ok := format["grammar"].(map[string]any); ok {
				if s, _ := nested["syntax"].(string); s != "" {
					syntax = s
				}
				definition, _ = nested["definition"].(string)
			}
		}
		if definition != "" {
			if len(definition) > responsesCustomToolMaxGrammarBytes {
				definition = definition[:responsesCustomToolMaxGrammarBytes]
			}
			description = strings.TrimSpace(description + "\n\nThe input must follow this " + syntax + " grammar:\n" + definition)
		}
	}
	return map[string]any{
		"name":        tool["name"],
		"description": description,
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"input": map[string]any{"type": "string", "description": "The raw tool input."},
			},
			"required":             []any{"input"},
			"additionalProperties": false,
		},
	}
}

func responsesCustomToolNames(tools []map[string]any) map[string]bool {
	names := map[string]bool{}
	var visit func([]map[string]any)
	visit = func(list []map[string]any) {
		for _, tool := range list {
			switch typ, _ := tool["type"].(string); typ {
			case "custom":
				if name, _ := tool["name"].(string); name != "" {
					names[name] = true
				}
			case "namespace":
				visit(responsesNestedTools(tool["tools"]))
			}
		}
	}
	visit(tools)
	if len(names) == 0 {
		return nil
	}
	return names
}

// responsesReasoningEffort passes `reasoning.effort` through as the chat
// `reasoning_effort` (SPEC-018 §3.12). The accepted set is the chat path's
// set, `max` included (#2363).
func responsesValidateReasoningEffort(reasoning any) (string, *responsesTranslationError) {
	if reasoning == nil {
		return "", nil
	}
	object, ok := reasoning.(map[string]any)
	if !ok {
		return "", &responsesTranslationError{code: "invalid_request", param: "reasoning", message: "reasoning must be an object"}
	}
	for k, v := range object {
		if k != "effort" && k != "summary" && k != "generate_summary" {
			return "", &responsesTranslationError{code: "unsupported_parameter", param: "reasoning." + k, message: fmt.Sprintf("reasoning.%s is not supported", k)}
		}
		if (k == "summary" || k == "generate_summary") && v != nil {
			if _, ok := v.(string); !ok {
				return "", &responsesTranslationError{code: "invalid_request", param: "reasoning." + k, message: fmt.Sprintf("reasoning.%s must be a string", k)}
			}
		}
	}
	rawEffort, hasEffort := object["effort"]
	if !hasEffort || rawEffort == nil {
		return "", nil
	}
	effort, ok := rawEffort.(string)
	if !ok {
		return "", &responsesTranslationError{code: "invalid_request", param: "reasoning.effort", message: "reasoning.effort must be a string"}
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return effort, nil
	default:
		return "", &responsesTranslationError{code: "unsupported_parameter", param: "reasoning.effort", message: fmt.Sprintf("reasoning.effort %q is not supported", effort)}
	}
}

func responsesReasoningEffort(reasoning any) string {
	effort, err := responsesValidateReasoningEffort(reasoning)
	if err != nil {
		return ""
	}
	return effort
}

// responsesCustomToolInput is the `input` string of a custom tool call's
// arguments, or the raw arguments when they are not that object.
func responsesCustomToolInput(arguments string) string {
	var object map[string]any
	if json.Unmarshal([]byte(arguments), &object) == nil {
		if input, ok := object["input"].(string); ok {
			return input
		}
	}
	return arguments
}

func responsesToolsEchoFromChatTools(tools []map[string]any) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		if typ, _ := tool["type"].(string); typ == "custom" {
			if custom, ok := tool["custom"].(map[string]any); ok {
				echo := map[string]any{"type": "custom"}
				for _, key := range []string{"name", "description"} {
					if value, ok := custom[key]; ok {
						echo[key] = value
					}
				}
				if rawFmt, hasFmt := custom["format"]; hasFmt {
					echo["format"] = responsesCustomToolEchoFormat(rawFmt)
				}
				out = append(out, echo)
			}
			continue
		}
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			continue
		}
		echo := map[string]any{"type": "function"}
		for _, key := range []string{"name", "description", "parameters", "strict"} {
			if value, ok := fn[key]; ok {
				echo[key] = value
			}
		}
		out = append(out, echo)
	}
	return out
}

func responsesCustomToolEchoFormat(raw any) any {
	fmtMap, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	if typ, _ := fmtMap["type"].(string); typ == "grammar" {
		if nested, ok := fmtMap["grammar"].(map[string]any); ok {
			out := map[string]any{"type": "grammar"}
			if syntax, ok := nested["syntax"]; ok {
				out["syntax"] = syntax
			}
			if def, ok := nested["definition"]; ok {
				out["definition"] = def
			}
			return out
		}
	}
	return fmtMap
}

func responsesNestedTools(v any) []map[string]any {
	switch typed := v.(type) {
	case []map[string]any:
		return typed
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if tool, ok := item.(map[string]any); ok {
				out = append(out, tool)
			}
		}
		return out
	default:
		return nil
	}
}

func validateResponsesCustomToolChoiceTypeMismatch(choice any, reqTools []map[string]any) *responsesTranslationError {
	m, ok := choice.(map[string]any)
	if !ok {
		return nil
	}
	typ, _ := m["type"].(string)
	name, _ := m["name"].(string)
	if typ == "custom" && name == "" {
		if cm, ok := m["custom"].(map[string]any); ok {
			name, _ = cm["name"].(string)
		}
	}
	if name == "" || (typ != "function" && typ != "custom") {
		return nil
	}
	var checkList func([]map[string]any) string
	checkList = func(list []map[string]any) string {
		for _, t := range list {
			tType, _ := t["type"].(string)
			switch tType {
			case "function", "custom":
				if n, _ := t["name"].(string); n == name {
					return tType
				}
			case "namespace":
				if got := checkList(responsesNestedTools(t["tools"])); got != "" {
					return got
				}
			}
		}
		return ""
	}
	if declType := checkList(reqTools); declType != "" && declType != typ {
		return &responsesTranslationError{
			code:    "unsupported_parameter",
			param:   "tool_choice",
			message: fmt.Sprintf("tool_choice type %q does not match declared tool type %q for %q", typ, declType, name),
		}
	}
	return nil
}

func responsesToolChoiceToChatToolChoice(choice any, tools []map[string]any) (any, *responsesTranslationError) {
	if s, ok := choice.(string); ok {
		switch s {
		case "auto", "none":
			return choice, nil
		case "required":
			if len(tools) == 0 {
				return nil, &responsesTranslationError{code: "unsupported_parameter", param: "tool_choice", message: "tool_choice requires at least one supported function tool"}
			}
			return choice, nil
		default:
			return nil, &responsesTranslationError{code: "unsupported_parameter", param: "tool_choice", message: fmt.Sprintf("tool_choice %q is not supported", s)}
		}
	}
	m, ok := choice.(map[string]any)
	if !ok {
		return nil, &responsesTranslationError{code: "unsupported_parameter", param: "tool_choice", message: "tool_choice must be a supported string or function selection"}
	}
	// A named `custom` selection picks either the native custom tool (when
	// passed through) or the wrapper function serving that custom tool.
	if typ, _ := m["type"].(string); typ == "function" || typ == "custom" {
		name, _ := m["name"].(string)
		if name == "" && typ == "custom" {
			if cm, ok := m["custom"].(map[string]any); ok {
				name, _ = cm["name"].(string)
			}
		}
		if name != "" {
			kind := responsesChatToolKindForName(tools, name)
			if kind == "" {
				return nil, &responsesTranslationError{code: "unsupported_parameter", param: "tool_choice", message: fmt.Sprintf("tool_choice references unavailable function tool %q", name)}
			}
			if typ == "function" && kind == "custom" {
				return nil, &responsesTranslationError{code: "unsupported_parameter", param: "tool_choice", message: fmt.Sprintf("tool_choice type \"function\" cannot select custom tool %q", name)}
			}
			if typ == "custom" && kind == "custom" {
				return map[string]any{"type": "custom", "custom": map[string]any{"name": name}}, nil
			}
			return map[string]any{"type": "function", "function": map[string]any{"name": name}}, nil
		}
	}
	return nil, &responsesTranslationError{code: "unsupported_parameter", param: "tool_choice", message: "tool_choice is not supported by the Responses facade"}
}

func responsesChatToolsContainName(tools []map[string]any, name string) bool {
	return responsesChatToolKindForName(tools, name) != ""
}

func responsesChatToolKindForName(tools []map[string]any, name string) string {
	for _, tool := range tools {
		if typ, _ := tool["type"].(string); typ == "custom" {
			if custom, _ := tool["custom"].(map[string]any); custom != nil {
				if got, _ := custom["name"].(string); got == name {
					return "custom"
				}
			}
		}
		fn, _ := tool["function"].(map[string]any)
		if got, _ := fn["name"].(string); got == name {
			return "function"
		}
	}
	return ""
}

func (a *responsesAdapter) translateNonStreamingResponse(body []byte) ([]byte, error) {
	var chat struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Usage   struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			CachedPromptTokens  int64 `json:"cached_prompt_tokens"`
			CompletionTokens    int64 `json:"completion_tokens"`
			TotalTokens         int64 `json:"total_tokens"`
			PromptTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionTokensDetails json.RawMessage `json:"completion_tokens_details"`
		} `json:"usage"`
		Choices []struct {
			Message      json.RawMessage `json:"message"`
			FinishReason string          `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &chat); err != nil {
		return nil, err
	}
	id := responsesIDFromChatID(chat.ID, a.requestID)
	created := chat.Created
	if created == 0 {
		created = a.now().Unix()
	}
	model := chat.Model
	if model == "" {
		model = a.model
	}
	output := []map[string]any{}
	if len(chat.Choices) == 0 {
		return nil, fmt.Errorf("missing choices")
	}
	if len(bytes.TrimSpace(chat.Choices[0].Message)) == 0 || jsonRawIsNull(chat.Choices[0].Message) {
		return nil, fmt.Errorf("missing assistant message")
	}
	var msg struct {
		Role             string          `json:"role"`
		Content          any             `json:"content"`
		ReasoningContent json.RawMessage `json:"reasoning_content"`
		Reasoning        json.RawMessage `json:"reasoning"`
		Refusal          *string         `json:"refusal"`
		FunctionCall     *struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function_call"`
		ToolCalls []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
			Custom struct {
				Name  string `json:"name"`
				Input string `json:"input"`
			} `json:"custom"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(chat.Choices[0].Message, &msg); err != nil {
		return nil, err
	}
	text := stripThinkBlocks(responsesContentToText(msg.Content))
	if msg.Refusal != nil {
		text = strings.TrimSpace(text + *msg.Refusal)
	}
	reasoning := firstNonEmpty(extractReasoningText(msg.ReasoningContent), extractReasoningText(msg.Reasoning))
	if reasoning != "" {
		output = append(output, responsesReasoningItem("rs_"+idSuffix(id), reasoning))
	}
	if text != "" {
		output = append(output, map[string]any{
			"id":      "msg_" + idSuffix(id),
			"type":    "message",
			"role":    "assistant",
			"status":  "completed",
			"content": []map[string]any{{"type": "output_text", "text": text, "annotations": []any{}}},
		})
	}
	for _, tc := range msg.ToolCalls {
		callID := tc.ID
		if callID == "" {
			callID = "call_" + idSuffix(id)
		}
		if tc.Type == "custom" || tc.Custom.Name != "" || tc.Custom.Input != "" {
			output = append(output, map[string]any{
				"id":      "ctc_" + idSuffix(callID),
				"type":    "custom_tool_call",
				"call_id": callID,
				"name":    tc.Custom.Name,
				"input":   tc.Custom.Input,
				"status":  "completed",
			})
			continue
		}
		if tc.Type != "" && tc.Type != "function" {
			continue
		}
		if a.customToolNames[tc.Function.Name] {
			output = append(output, map[string]any{
				"id":      "ctc_" + idSuffix(callID),
				"type":    "custom_tool_call",
				"call_id": callID,
				"name":    tc.Function.Name,
				"input":   responsesCustomToolInput(tc.Function.Arguments),
				"status":  "completed",
			})
			continue
		}
		output = append(output, map[string]any{
			"id":        "fc_" + idSuffix(callID),
			"type":      "function_call",
			"call_id":   callID,
			"name":      tc.Function.Name,
			"arguments": tc.Function.Arguments,
			"status":    "completed",
		})
	}
	if msg.FunctionCall != nil {
		callID := "call_" + idSuffix(id)
		output = append(output, map[string]any{
			"id":        "fc_" + idSuffix(callID),
			"type":      "function_call",
			"call_id":   callID,
			"name":      msg.FunctionCall.Name,
			"arguments": msg.FunctionCall.Arguments,
			"status":    "completed",
		})
	}
	status := "completed"
	incompleteDetails := any(nil)
	_, status, incompleteDetails = responsesTerminalFromFinishReason(chat.Choices[0].FinishReason)
	resp := a.responseObjectWith(id, created, status, output, responsesUsageMap(
		chat.Usage.PromptTokens,
		observedCachedTokensFromCounts(chat.Usage.CachedPromptTokens, chat.Usage.PromptTokensDetails.CachedTokens),
		chat.Usage.CompletionTokens,
		chat.Usage.TotalTokens,
		sanitizedReasoningTokens(chat.Usage.CompletionTokensDetails, chat.Usage.CompletionTokens),
	))
	resp["incomplete_details"] = incompleteDetails
	return json.Marshal(resp)
}

func (a *responsesAdapter) handleChatStreamLine(line string) {
	if a.streamTerminal {
		if data, ok := sseDataValue(strings.TrimSpace(line)); ok && data != "[DONE]" {
			if a.streamOutcome == "" || a.streamOutcome == "ok" {
				a.streamOutcome = "invalid_provider_response"
			}
			a.writeErr = fmt.Errorf("provider data after Responses terminal")
		}
		return
	}
	trimmed := strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return
	}
	data, ok := sseDataValue(trimmed)
	if !ok {
		return
	}
	if data == "[DONE]" {
		a.emitStreamDone()
		return
	}
	var errorFrame struct {
		Error *responsesStreamError `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &errorFrame); err == nil && errorFrame.Error != nil {
		a.emitStreamFailed(errorFrame.Error)
		return
	}
	var chunk struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Usage   *struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			CachedPromptTokens  int64 `json:"cached_prompt_tokens"`
			CompletionTokens    int64 `json:"completion_tokens"`
			TotalTokens         int64 `json:"total_tokens"`
			PromptTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionTokensDetails json.RawMessage `json:"completion_tokens_details"`
		} `json:"usage"`
		Choices []struct {
			Delta struct {
				Content          *string         `json:"content"`
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				Reasoning        json.RawMessage `json:"reasoning"`
				Refusal          *string         `json:"refusal"`
				FunctionCall     *struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function_call"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
					Custom struct {
						Name  string `json:"name"`
						Input string `json:"input"`
					} `json:"custom"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		a.emitStreamFailed(&responsesStreamError{Message: "Service returned an invalid response. Please try again.", Type: "api_error", Code: "stream_malformed"})
		return
	}
	if chunk.ID != "" && a.responseID == "" {
		a.responseID = responsesIDFromChatID(chunk.ID, a.requestID)
	}
	if chunk.Model != "" {
		a.model = chunk.Model
	}
	if chunk.Usage != nil {
		a.streamUsage = responsesUsageMap(chunk.Usage.PromptTokens, observedCachedTokensFromCounts(chunk.Usage.CachedPromptTokens, chunk.Usage.PromptTokensDetails.CachedTokens), chunk.Usage.CompletionTokens, chunk.Usage.TotalTokens, sanitizedReasoningTokens(chunk.Usage.CompletionTokensDetails, chunk.Usage.CompletionTokens))
	}
	if len(chunk.Choices) == 0 {
		return
	}
	delta := chunk.Choices[0].Delta
	if reasoning := firstNonEmpty(extractReasoningText(delta.ReasoningContent), extractReasoningText(delta.Reasoning)); reasoning != "" {
		a.emitReasoningDelta(reasoning)
	}
	if delta.Content != nil {
		a.emitTextDelta(a.filterThinkContent(*delta.Content))
	}
	if delta.Refusal != nil {
		a.emitTextDelta(*delta.Refusal)
	}
	for _, tc := range delta.ToolCalls {
		if tc.Type == "custom" || tc.Custom.Name != "" || tc.Custom.Input != "" {
			a.emitNativeCustomToolCallDelta(tc.Index, tc.ID, tc.Custom.Name, tc.Custom.Input)
			continue
		}
		a.emitToolCallDelta(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
	}
	if delta.FunctionCall != nil {
		a.emitToolCallDelta(0, "", delta.FunctionCall.Name, delta.FunctionCall.Arguments)
	}
	if chunk.Choices[0].FinishReason != nil {
		a.finishReason = *chunk.Choices[0].FinishReason
	}
	a.flush()
}

// emitReasoningDelta streams provider reasoning_content as a `reasoning`
// output item with `reasoning_text` content (the OpenAI Responses shape that
// Codex CLI records and sends back).
func (a *responsesAdapter) emitReasoningDelta(delta string) {
	// Reasoning arriving after a message or call item opened would land after
	// the output it did not lead to; it is not returned (SPEC-006-R025).
	if delta == "" || a.textOpen || len(a.toolCalls) > 0 {
		return
	}
	if !a.reasoningOpen {
		a.reasoningID = "rs_" + idSuffix(a.effectiveResponseID())
		a.reasoningOut = a.nextOutputIndex()
		a.emitResponsesSSE("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": a.reasoningOut,
			"item":            map[string]any{"id": a.reasoningID, "type": "reasoning", "summary": []any{}, "content": []any{}},
			"sequence_number": a.nextSeq(),
		})
		a.emitResponsesSSE("response.content_part.added", map[string]any{
			"type": "response.content_part.added", "item_id": a.reasoningID, "output_index": a.reasoningOut, "content_index": 0,
			"part":            map[string]any{"type": "reasoning_text", "text": ""},
			"sequence_number": a.nextSeq(),
		})
		a.reasoningOpen = true
		a.reasoning.Reset()
	}
	a.reasoning.WriteString(delta)
	a.emitResponsesSSE("response.reasoning_text.delta", map[string]any{
		"type": "response.reasoning_text.delta", "item_id": a.reasoningID, "output_index": a.reasoningOut, "content_index": 0,
		"delta": delta, "sequence_number": a.nextSeq(),
	})
}

// closeReasoning finishes an open reasoning item. It runs before any message
// or call item opens, so the reasoning precedes the output it led to.
func (a *responsesAdapter) closeReasoning() {
	if !a.reasoningOpen {
		return
	}
	a.reasoningOpen = false
	text := a.reasoning.String()
	a.emitResponsesSSE("response.reasoning_text.done", map[string]any{
		"type": "response.reasoning_text.done", "item_id": a.reasoningID, "output_index": a.reasoningOut, "content_index": 0,
		"text": text, "sequence_number": a.nextSeq(),
	})
	a.emitResponsesSSE("response.content_part.done", map[string]any{
		"type": "response.content_part.done", "item_id": a.reasoningID, "output_index": a.reasoningOut, "content_index": 0,
		"part": map[string]any{"type": "reasoning_text", "text": text}, "sequence_number": a.nextSeq(),
	})
	item := responsesReasoningItem(a.reasoningID, text)
	a.emitResponsesSSE("response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": a.reasoningOut, "item": item, "sequence_number": a.nextSeq(),
	})
	a.reasoningDone = append(a.reasoningDone, responsesOutputEntry{index: a.reasoningOut, item: item})
}

// responsesReasoningItem is a completed Responses `reasoning` output item.
// `summary` is always present: Codex CLI requires it to parse the item.
func responsesReasoningItem(id, text string) map[string]any {
	return map[string]any{
		"id":      id,
		"type":    "reasoning",
		"summary": []any{},
		"content": []map[string]any{{"type": "reasoning_text", "text": text}},
	}
}

func (a *responsesAdapter) emitTextDelta(delta string) {
	if delta == "" {
		return
	}
	a.closeReasoning()
	if a.messageID == "" {
		a.messageID = "msg_" + idSuffix(a.effectiveResponseID())
	}
	if !a.textOpen {
		a.messageOut = a.nextOutputIndex()
		a.emitResponsesSSE("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": a.messageOut,
			"item":            map[string]any{"id": a.messageID, "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}},
			"sequence_number": a.nextSeq(),
		})
		a.emitResponsesSSE("response.content_part.added", map[string]any{
			"type": "response.content_part.added", "item_id": a.messageID, "output_index": a.messageOut, "content_index": 0,
			"part":            map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
			"sequence_number": a.nextSeq(),
		})
		a.textOpen = true
	}
	a.text.WriteString(delta)
	a.emitResponsesSSE("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": a.messageID, "output_index": a.messageOut, "content_index": 0,
		"delta": delta, "sequence_number": a.nextSeq(),
	})
}

func (a *responsesAdapter) emitNativeCustomToolCallDelta(index int, id, name, input string) {
	tc := a.toolCalls[index]
	if tc == nil {
		callID := id
		if callID == "" {
			callID = fmt.Sprintf("call_%s_%d", idSuffix(a.effectiveResponseID()), index)
		}
		tc = &responsesStreamToolCall{ID: "fc_" + idSuffix(callID), CallID: callID, Name: name, Custom: true, NativeCustom: true}
		a.toolCalls[index] = tc
	}
	a.closeReasoning()
	if name != "" {
		tc.Name = name
	}
	if !tc.Opened {
		tc.Output = a.nextOutputIndex()
		tc.Opened = true
	}
	tc.Custom = true
	tc.NativeCustom = true
	tc.Arguments.WriteString(input)
}

func (a *responsesAdapter) emitToolCallDelta(index int, id, name, arguments string) {
	tc := a.toolCalls[index]
	if tc == nil {
		callID := id
		if callID == "" {
			callID = fmt.Sprintf("call_%s_%d", idSuffix(a.effectiveResponseID()), index)
		}
		tc = &responsesStreamToolCall{ID: "fc_" + idSuffix(callID), CallID: callID, Name: name}
		a.toolCalls[index] = tc
	}
	a.closeReasoning()
	if name != "" {
		tc.Name = name
	}
	if tc.NativeCustom || (tc.Name != "" && a.customToolNames[tc.Name]) {
		// A custom call's input is accumulated and emitted whole when the call
		// completes; do not emit function_call events even across split chunks.
		if !tc.Opened {
			tc.Output = a.nextOutputIndex()
			tc.Opened = true
		}
		tc.Custom = true
		tc.Arguments.WriteString(arguments)
		return
	}
	if tc.Name == "" {
		// Defer opening function_call until name resolves so a split custom-tool
		// name chunk cannot emit conflicting function_call items or deltas.
		tc.Arguments.WriteString(arguments)
		return
	}
	if !tc.Opened {
		tc.Output = a.nextOutputIndex()
		a.emitResponsesSSE("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": tc.Output,
			"item":            map[string]any{"id": tc.ID, "type": "function_call", "call_id": tc.CallID, "name": tc.Name, "arguments": "", "status": "in_progress"},
			"sequence_number": a.nextSeq(),
		})
		tc.Opened = true
		if buffered := tc.Arguments.String(); buffered != "" {
			a.emitResponsesSSE("response.function_call_arguments.delta", map[string]any{
				"type": "response.function_call_arguments.delta", "item_id": tc.ID, "output_index": tc.Output,
				"delta": buffered, "sequence_number": a.nextSeq(),
			})
		}
	}
	if arguments != "" {
		tc.Arguments.WriteString(arguments)
		a.emitResponsesSSE("response.function_call_arguments.delta", map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": tc.ID, "output_index": tc.Output,
			"delta": arguments, "sequence_number": a.nextSeq(),
		})
	}
}

// drainPendingStreamLine handles a final upstream line that arrived without
// its trailing newline.
func (a *responsesAdapter) drainPendingStreamLine() {
	if a.lineBuf.Len() > 0 && a.status == http.StatusOK {
		a.handleChatStreamLine(a.lineBuf.String())
		a.lineBuf.Reset()
	}
}

// emitTruncatedStreamFailed ends a stream whose upstream closed with neither
// [DONE] nor a finish_reason (#2360): the answer is truncated, so the client
// gets response.failed, as the Messages adapter does
// (validateStreamComplete). It reports whether it emitted.
func (a *responsesAdapter) emitTruncatedStreamFailed() bool {
	if a.streamTerminal || strings.TrimSpace(a.finishReason) != "" {
		return false
	}
	a.streamOutcome = "invalid_provider_response"
	a.emitStreamFailed(&responsesStreamError{
		Message:   "Service returned an invalid response. Please try again.",
		Type:      "api_error",
		Code:      "invalid_provider_response",
		Retryable: true,
	})
	return true
}

func (a *responsesAdapter) emitStreamDone() {
	if a.streamTerminal {
		return
	}
	if remainder := a.flushThinkRemainder(); remainder != "" {
		a.emitTextDelta(remainder)
	}
	a.closeReasoning()
	entries := append([]responsesOutputEntry(nil), a.reasoningDone...)
	if a.textOpen {
		text := a.text.String()
		a.emitResponsesSSE("response.output_text.done", map[string]any{
			"type": "response.output_text.done", "item_id": a.messageID, "output_index": a.messageOut, "content_index": 0,
			"text": text, "sequence_number": a.nextSeq(),
		})
		part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
		a.emitResponsesSSE("response.content_part.done", map[string]any{
			"type": "response.content_part.done", "item_id": a.messageID, "output_index": a.messageOut, "content_index": 0,
			"part": part, "sequence_number": a.nextSeq(),
		})
		item := map[string]any{"id": a.messageID, "type": "message", "role": "assistant", "status": "completed", "content": []map[string]any{part}}
		a.emitResponsesSSE("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": a.messageOut, "item": item, "sequence_number": a.nextSeq(),
		})
		entries = append(entries, responsesOutputEntry{index: a.messageOut, item: item})
	}
	toolIndices := make([]int, 0, len(a.toolCalls))
	for idx := range a.toolCalls {
		toolIndices = append(toolIndices, idx)
	}
	sort.Ints(toolIndices)
	toolCalls := make([]*responsesStreamToolCall, 0, len(toolIndices))
	for _, idx := range toolIndices {
		tc := a.toolCalls[idx]
		if !tc.Opened {
			tc.Output = a.nextOutputIndex()
		}
		toolCalls = append(toolCalls, tc)
	}
	sort.Slice(toolCalls, func(i, j int) bool {
		return toolCalls[i].Output < toolCalls[j].Output
	})
	for _, tc := range toolCalls {
		args := tc.Arguments.String()
		if tc.Custom {
			tc.Opened = true
			input := args
			if !tc.NativeCustom {
				input = responsesCustomToolInput(args)
			}
			item := map[string]any{"id": "ctc_" + idSuffix(tc.CallID), "type": "custom_tool_call", "call_id": tc.CallID, "name": tc.Name, "input": input, "status": "completed"}
			a.emitResponsesSSE("response.output_item.added", map[string]any{
				"type": "response.output_item.added", "output_index": tc.Output, "item": item, "sequence_number": a.nextSeq(),
			})
			a.emitResponsesSSE("response.output_item.done", map[string]any{
				"type": "response.output_item.done", "output_index": tc.Output, "item": item, "sequence_number": a.nextSeq(),
			})
			entries = append(entries, responsesOutputEntry{index: tc.Output, item: item})
			continue
		}
		if !tc.Opened {
			a.emitResponsesSSE("response.output_item.added", map[string]any{
				"type": "response.output_item.added", "output_index": tc.Output,
				"item":            map[string]any{"id": tc.ID, "type": "function_call", "call_id": tc.CallID, "name": tc.Name, "arguments": "", "status": "in_progress"},
				"sequence_number": a.nextSeq(),
			})
			tc.Opened = true
			if args != "" {
				a.emitResponsesSSE("response.function_call_arguments.delta", map[string]any{
					"type": "response.function_call_arguments.delta", "item_id": tc.ID, "output_index": tc.Output,
					"delta": args, "sequence_number": a.nextSeq(),
				})
			}
		}
		a.emitResponsesSSE("response.function_call_arguments.done", map[string]any{
			"type": "response.function_call_arguments.done", "item_id": tc.ID, "output_index": tc.Output,
			"name": tc.Name, "arguments": args, "sequence_number": a.nextSeq(),
		})
		item := map[string]any{"id": tc.ID, "type": "function_call", "call_id": tc.CallID, "name": tc.Name, "arguments": args, "status": "completed"}
		a.emitResponsesSSE("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": tc.Output, "item": item, "sequence_number": a.nextSeq(),
		})
		entries = append(entries, responsesOutputEntry{index: tc.Output, item: item})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].index < entries[j].index })
	output := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		output = append(output, entry.item)
	}
	event, status, incompleteDetails := responsesTerminalFromFinishReason(a.finishReason)
	response := a.responseObjectWith(a.effectiveResponseID(), a.now().Unix(), status, output, a.streamUsage)
	response["incomplete_details"] = incompleteDetails
	a.emitResponsesSSE(event, map[string]any{
		"type": event, "response": response, "sequence_number": a.nextSeq(),
	})
	a.writeBytes([]byte("data: [DONE]\n\n"))
	a.flush()
	a.streamTerminal = true
}

type responsesStreamError struct {
	Message   string `json:"message"`
	Type      string `json:"type"`
	Code      string `json:"code"`
	Param     any    `json:"param"`
	Retryable any    `json:"retryable"`
}

func (a *responsesAdapter) emitStreamFailed(errFrame *responsesStreamError) {
	if a.streamTerminal {
		return
	}
	rawCode, rawType, rawMessage := "", "", ""
	var rawParam, rawRetryable any
	if errFrame != nil {
		rawCode = errFrame.Code
		rawType = errFrame.Type
		rawMessage = errFrame.Message
		rawParam = errFrame.Param
		rawRetryable = errFrame.Retryable
	}
	if gatewayCleanLengthTruncationTerminalCode(rawCode) {
		a.finishReason = "length"
		a.streamOutcome = gatewayCleanLengthTruncationSettlementOutcome(rawCode)
		a.emitStreamDone()
		return
	}
	a.closeReasoning()
	var retryableOverride *bool
	if b, ok := rawRetryable.(bool); ok {
		retryableOverride = &b
	}
	code, errType, message, retryable := sanitizeStreamErrorFields(rawCode, rawType, rawMessage, retryableOverride)
	if code != toolCallsDroppedCode {
		a.poisoned = true
		poisonDedupeCapture(a.dst)
		if a.streamOutcome == "" {
			a.streamOutcome = "invalid_provider_response"
		}
	}
	errorObject := map[string]any{"code": code, "message": message, "type": errType, "retryable": retryable}
	if safeParam := sanitizeErrorParam(rawParam); safeParam != nil {
		errorObject["param"] = safeParam
	}
	response := a.responseObjectWith(a.effectiveResponseID(), a.now().Unix(), "failed", nil, a.streamUsage)
	response["error"] = errorObject
	a.emitResponsesSSE("response.failed", map[string]any{
		"type": "response.failed", "response": response, "sequence_number": a.nextSeq(),
	})
	a.writeBytes([]byte("data: [DONE]\n\n"))
	a.flush()
	a.streamTerminal = true
}

func (a *responsesAdapter) emitResponsesSSE(event string, payload map[string]any) {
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

func (a *responsesAdapter) flush() {
	if f, ok := a.dst.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *responsesAdapter) writeBytes(p []byte) {
	if a.writeErr != nil {
		return
	}
	n, err := a.dst.Write(p)
	a.captureDedupeBytes(p[:n], err)
	if err != nil {
		a.writeErr = err
		return
	}
	if n != len(p) {
		a.writeErr = io.ErrShortWrite
	}
}

func (a *responsesAdapter) writeFinalBytes(p []byte) (int, error) {
	n, err := a.dst.Write(p)
	a.captureDedupeBytes(p[:n], err)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		a.writeErr = err
	}
	return n, err
}

func (a *responsesAdapter) setFallbackStreamUsage(promptTokens, completionTokens int64) {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	if a.streamUsage == nil {
		a.streamUsage = responsesUsageMap(promptTokens, 0, completionTokens, promptTokens+completionTokens, 0)
	}
}

func (a *responsesAdapter) settlementOutcome(defaultOutcome string) string {
	if a.streamOutcome != "" {
		return a.streamOutcome
	}
	return defaultOutcome
}

func (a *responsesAdapter) armDedupeCapture(limit int) {
	a.captureArmed = true
	a.captureCap = limit
}

func (a *responsesAdapter) captureDedupeBytes(p []byte, err error) {
	if !a.captureArmed || a.overflowed {
		return
	}
	if err != nil {
		a.capture = nil
		a.releaseDedupeCaptureBudget()
		return
	}
	// A capture that does not fit the process-wide in-flight budget stops
	// exactly as an oversize one does (body_budget.go).
	if len(a.capture)+len(p) > a.captureCap || !dedupeCaptureBudget.tryAcquire("", a.captureHeld, int64(len(p))) {
		a.overflowed = true
		a.capture = nil
		a.releaseDedupeCaptureBudget()
		return
	}
	a.captureHeld += int64(len(p))
	a.capture = append(a.capture, p...)
}

// releaseDedupeCaptureBudget returns the capture's share of the in-flight
// budget. The bytes themselves stay valid for a publish that already took
// them (the dedupe cache accounts for what it keeps).
func (a *responsesAdapter) releaseDedupeCaptureBudget() {
	dedupeCaptureBudget.release("", a.captureHeld)
	a.captureHeld = 0
}

func (a *responsesAdapter) dedupeCapture() []byte {
	if !a.captureArmed || a.overflowed || a.poisoned || a.writeErr != nil {
		return nil
	}
	return a.capture
}

func (a *responsesAdapter) dedupeDeliveredButUncacheable() bool {
	return a.captureArmed && a.overflowed && !a.poisoned && a.writeErr == nil
}

func (a *responsesAdapter) nextSeq() int64 {
	a.seq++
	return a.seq
}

func (a *responsesAdapter) nextOutputIndex() int {
	out := a.nextOut
	a.nextOut++
	return out
}

func (a *responsesAdapter) effectiveResponseID() string {
	if a.responseID == "" {
		a.responseID = "resp_" + idSuffix(a.requestID)
	}
	return a.responseID
}

func (a *responsesAdapter) responseObject(status string, output []map[string]any) map[string]any {
	return a.responseObjectWith(a.effectiveResponseID(), a.now().Unix(), status, output, nil)
}

func (a *responsesAdapter) responseObjectWith(id string, created int64, status string, output []map[string]any, usage map[string]any) map[string]any {
	if output == nil {
		output = []map[string]any{}
	}
	return map[string]any{
		"id":                   id,
		"object":               "response",
		"created_at":           created,
		"status":               status,
		"error":                nil,
		"incomplete_details":   nil,
		"instructions":         a.instructions,
		"max_output_tokens":    a.maxOutputTokens,
		"model":                a.model,
		"output":               output,
		"parallel_tool_calls":  a.parallelToolCalls,
		"previous_response_id": nil,
		"reasoning":            map[string]any{"effort": nil, "summary": nil},
		"store":                false,
		"temperature":          nil,
		"text":                 map[string]any{"format": firstNonNil(a.textFormat, map[string]any{"type": "text"})},
		"tool_choice":          firstNonNil(a.toolChoice, "auto"),
		"tools":                a.tools,
		"top_p":                nil,
		"truncation":           "disabled",
		"usage":                usage,
		"user":                 nil,
		"metadata":             map[string]any{},
	}
}

func responsesTerminalFromFinishReason(reason string) (event, status string, incompleteDetails any) {
	switch reason {
	case "length":
		return "response.incomplete", "incomplete", map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		return "response.incomplete", "incomplete", map[string]any{"reason": "content_filter"}
	}
	return "response.completed", "completed", nil
}

// responsesUsageMap mirrors the chat usage. reasoning is the provider's
// completion_tokens_details.reasoning_tokens, already inside completion.
func responsesUsageMap(prompt, cached, completion, total, reasoning int64) map[string]any {
	return map[string]any{
		"input_tokens":         prompt,
		"output_tokens":        completion,
		"total_tokens":         total,
		"input_tokens_details": map[string]any{"cached_tokens": cached, "cache_write_tokens": 0},
		"output_tokens_details": map[string]any{
			"reasoning_tokens": reasoning,
		},
	}
}

func firstNonNil(v any, fallback any) any {
	if v != nil {
		return v
	}
	return fallback
}

func responsesIDFromChatID(chatID, requestID string) string {
	source := chatID
	if source == "" {
		source = requestID
	}
	return "resp_" + idSuffix(source)
}

var nonIDChar = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func idSuffix(id string) string {
	id = strings.Trim(nonIDChar.ReplaceAllString(id, "_"), "_")
	if id == "" {
		return "generated"
	}
	if len(id) > 48 {
		return id[len(id)-48:]
	}
	return id
}

var thinkBlockRE = regexp.MustCompile(`(?s)<think>.*?</think>`)

func stripThinkBlocks(s string) string {
	s = thinkBlockRE.ReplaceAllString(s, "")
	if start := strings.LastIndex(s, "<think>"); start >= 0 {
		s = s[:start]
	}
	return strings.TrimSpace(s)
}

// keptBytes is what the adapter keeps of the client request for the rest of
// the request (it echoes them in its answer), costed like decodedJSONBytes;
// the request body hold charges it (chat_proxy.go). Fields it reads and
// drops are not charged.
func (a *responsesAdapter) keptBytes() int64 {
	n := int64(len(a.model)+len(a.promptCacheKey)) + decodedBlocksBytes(a.tools) +
		decodedValueBytes(a.toolChoice) + decodedValueBytes(a.textFormat)
	if a.instructions != nil {
		n += int64(len(*a.instructions))
	}
	for name := range a.customToolNames {
		n += decodedJSONValueBytes + int64(len(name))
	}
	return n
}
