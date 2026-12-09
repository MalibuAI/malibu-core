package flopbridge

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxChatRequestBytes = 2 << 20 // 2 MiB matching gateway chat limit

type chatCompletionRequest struct {
	Model               string           `json:"model"`
	Messages            []map[string]any `json:"messages"`
	MaxCompletionTokens *int             `json:"max_completion_tokens"`
	MaxTokens           *int             `json:"max_tokens"`
	Temperature         *float64         `json:"temperature"`
	TopP                *float64         `json:"top_p"`
	Seed                *int64           `json:"seed"`
	Stop                any              `json:"stop"`
	PresencePenalty     *float64         `json:"presence_penalty"`
	FrequencyPenalty    *float64         `json:"frequency_penalty"`
	LogitBias           map[string]any   `json:"logit_bias"`
	Tools               []any            `json:"tools"`
	ToolChoice          any              `json:"tool_choice"`
	ParallelToolCalls   *bool            `json:"parallel_tool_calls"`
	ResponseFormat      any              `json:"response_format"`
	ReasoningEffort     string           `json:"reasoning_effort"`
	Stream              bool             `json:"stream"`
	N                   *int             `json:"n"`
}

type chatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []chatCompletionChoice `json:"choices"`
	Usage   usagePayload           `json:"usage"`
}

type chatCompletionChoice struct {
	Index        int               `json:"index"`
	Message      chatChoiceMessage `json:"message"`
	FinishReason string            `json:"finish_reason"`
}

type chatChoiceMessage struct {
	Role             string     `json:"role"`
	Content          *string    `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
}

type usagePayload struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type chatStreamChunk struct {
	ID      string                  `json:"id"`
	Object  string                  `json:"object"`
	Created int64                   `json:"created"`
	Model   string                  `json:"model"`
	Choices []chatStreamChoiceDelta `json:"choices"`
	Usage   *usagePayload           `json:"usage,omitempty"`
}

type chatStreamChoiceDelta struct {
	Index        int          `json:"index"`
	Delta        chatDeltaMsg `json:"delta"`
	FinishReason *string      `json:"finish_reason"`
}

type chatDeltaMsg struct {
	Role             string              `json:"role,omitempty"`
	Content          *string             `json:"content,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	ToolCalls        []streamingToolCall `json:"tool_calls,omitempty"`
}

type streamingToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIErrorEnvelope struct {
	Error openAIErrorBody `json:"error"`
}

type openAIErrorBody struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

type parsedChatInput struct {
	RequestedModel  string
	ModelCfg        ModelConfig
	RequestedTokens int
	Stream          bool
	Chat            ChatTurnPayload
}

func decodeAndSanitizeChatRequest(w http.ResponseWriter, r *http.Request, cfg Config) (parsedChatInput, int, string, error) {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if ct != "" && !strings.HasPrefix(ct, "application/json") {
		return parsedChatInput{}, http.StatusUnsupportedMediaType, "invalid_request_error", errors.New("Content-Type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatRequestBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return parsedChatInput{}, http.StatusRequestEntityTooLarge, "invalid_request_error", errors.New("request body too large")
		}
		return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("failed to read request body")
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &rawMap); err != nil {
		return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("invalid JSON request body")
	}
	if val, hasMinerPin := rawMap["miner_ss58"]; hasMinerPin && !bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
		return parsedChatInput{}, http.StatusBadRequest, "miner_pinning_forbidden", errors.New("miner_ss58 pinning is forbidden")
	}
	var req chatCompletionRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("invalid JSON request body")
	}
	if req.N != nil && *req.N != 1 {
		return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("only n=1 is supported")
	}
	if strings.TrimSpace(req.Model) == "" {
		return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("model is required")
	}
	modelCfg, ok := cfg.ResolveModel(req.Model)
	if !ok {
		return parsedChatInput{}, http.StatusNotFound, "model_not_found", fmt.Errorf("model %q is not configured on flop-bridge", req.Model)
	}
	if len(req.Messages) == 0 {
		return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("messages must be non-empty")
	}
	sanitizedMsgs := make([]map[string]any, 0, len(req.Messages))
	for i, msg := range req.Messages {
		roleRaw, _ := msg["role"].(string)
		role := strings.ToLower(strings.TrimSpace(roleRaw))
		switch role {
		case "system", "user", "assistant", "tool":
		case "developer":
			role = "system"
		default:
			return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", fmt.Errorf("messages[%d].role %q is invalid", i, roleRaw)
		}
		cloned := make(map[string]any, len(msg))
		for k, v := range msg {
			cloned[k] = v
		}
		cloned["role"] = role
		sanitizedMsgs = append(sanitizedMsgs, cloned)
	}

	reqTokens := 0
	if req.MaxCompletionTokens != nil {
		if *req.MaxCompletionTokens <= 0 {
			return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("max_completion_tokens must be positive")
		}
		reqTokens = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil {
		if *req.MaxTokens <= 0 {
			return parsedChatInput{}, http.StatusBadRequest, "invalid_request_error", errors.New("max_tokens must be positive")
		}
		reqTokens = *req.MaxTokens
	}
	modelCap := cfg.Session.MaxTokens
	if modelCfg.MaxTokens > 0 {
		modelCap = modelCfg.MaxTokens
	}
	if reqTokens > 0 && modelCap > 0 && reqTokens > modelCap {
		reqTokens = modelCap
	}

	version := "flop.chat-turn.v1"
	if len(req.Tools) > 0 || req.ToolChoice != nil || req.ParallelToolCalls != nil || req.ResponseFormat != nil || strings.TrimSpace(req.ReasoningEffort) != "" {
		version = "flop.chat-turn.v2"
	}
	// Strip gateway-specific fields (store, prompt_cache_key, stream_options) by
	// projecting only FLOP CHAT_TURN_KEYS into ChatTurnPayload.
	chat := ChatTurnPayload{
		Version:           version,
		Model:             modelCfg.UpstreamID,
		Messages:          sanitizedMsgs,
		Temperature:       req.Temperature,
		TopP:              req.TopP,
		MaxTokens:         reqTokens,
		Seed:              req.Seed,
		Stop:              req.Stop,
		PresencePenalty:   req.PresencePenalty,
		FrequencyPenalty:  req.FrequencyPenalty,
		LogitBias:         req.LogitBias,
		Tools:             req.Tools,
		ToolChoice:        req.ToolChoice,
		ParallelToolCalls: req.ParallelToolCalls,
		ResponseFormat:    req.ResponseFormat,
		ReasoningEffort:   strings.TrimSpace(req.ReasoningEffort),
		Stream:            false, // Direct sessions settle synchronously per turn.
	}
	return parsedChatInput{
		RequestedModel:  req.Model,
		ModelCfg:        modelCfg,
		RequestedTokens: reqTokens,
		Stream:          req.Stream,
		Chat:            chat,
	}, 0, "", nil
}

func buildUsage(req ChatTurnPayload, res SessionResult) usagePayload {
	pt := res.PromptTokens
	ct := res.CompletionTokens
	if pt == 0 && len(req.Messages) > 0 {
		pt = estimateMessageTokens(req.Messages)
	}
	if ct == 0 && (len(res.Reply) > 0 || len(res.ReasoningContent) > 0) {
		ct = max(1, (len(res.Reply)+len(res.ReasoningContent)+3)/4)
	}
	return usagePayload{
		PromptTokens:     pt,
		CompletionTokens: ct,
		TotalTokens:      pt + ct,
	}
}

func estimateMessageTokens(msgs []map[string]any) int {
	chars := 0
	for _, m := range msgs {
		if c, ok := m["content"].(string); ok {
			chars += len(c)
		}
	}
	return max(1, (chars+3)/4)
}

func writeJSONCompletion(w http.ResponseWriter, model string, chat ChatTurnPayload, res SessionResult) {
	id := randomCompletionID()
	created := time.Now().Unix()
	var contentPtr *string
	if res.Reply != "" || len(res.ToolCalls) == 0 {
		replyCopy := res.Reply
		contentPtr = &replyCopy
	}
	finish := res.FinishReason
	if finish == "" {
		finish = "stop"
	}
	resp := chatCompletionResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []chatCompletionChoice{
			{
				Index: 0,
				Message: chatChoiceMessage{
					Role:             "assistant",
					Content:          contentPtr,
					ReasoningContent: res.ReasoningContent,
					ToolCalls:        res.ToolCalls,
				},
				FinishReason: finish,
			},
		},
		Usage: buildUsage(chat, res),
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeSSECompletion(w http.ResponseWriter, model string, chat ChatTurnPayload, res SessionResult) {
	id := randomCompletionID()
	created := time.Now().Unix()
	flusher, _ := w.(http.Flusher)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeChunk := func(chunk chatStreamChunk) error {
		b, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	delta := chatDeltaMsg{
		Role:             "assistant",
		ReasoningContent: res.ReasoningContent,
	}
	if res.Reply != "" || len(res.ToolCalls) == 0 {
		replyCopy := res.Reply
		delta.Content = &replyCopy
	}
	if len(res.ToolCalls) > 0 {
		calls := make([]streamingToolCall, 0, len(res.ToolCalls))
		for i, tc := range res.ToolCalls {
			st := streamingToolCall{
				Index:    i,
				ID:       tc.ID,
				Type:     tc.Type,
				Function: tc.Function,
			}
			calls = append(calls, st)
		}
		delta.ToolCalls = calls
	}

	if err := writeChunk(chatStreamChunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: []chatStreamChoiceDelta{
			{Index: 0, Delta: delta, FinishReason: nil},
		},
	}); err != nil {
		return
	}

	finish := res.FinishReason
	if finish == "" {
		finish = "stop"
	}
	if err := writeChunk(chatStreamChunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: []chatStreamChoiceDelta{
			{Index: 0, Delta: chatDeltaMsg{}, FinishReason: &finish},
		},
	}); err != nil {
		return
	}

	u := buildUsage(chat, res)
	if err := writeChunk(chatStreamChunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: []chatStreamChoiceDelta{},
		Usage:   &u,
	}); err != nil {
		return
	}

	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, code, msg string) {
	writeJSON(w, status, openAIErrorEnvelope{
		Error: openAIErrorBody{
			Message: msg,
			Type:    errType,
			Code:    code,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
	_, _ = io.WriteString(w, "\n")
}

func randomCompletionID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("flopcmpl-%d", time.Now().UnixNano())
	}
	return "flopcmpl-" + hex.EncodeToString(raw[:])
}
