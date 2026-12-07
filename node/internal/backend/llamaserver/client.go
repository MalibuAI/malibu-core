// Package llamaserver implements an HTTP/SSE OpenAI-compatible client for a
// local llama.cpp llama-server backend.
package llamaserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrContextExceeded indicates the prompt or requested completion exceeded n_ctx.
	ErrContextExceeded = errors.New("request exceeds llama-server context window")
	// ErrServerLoading indicates llama-server returned 503 while still loading the model.
	ErrServerLoading = errors.New("llama-server is loading model")
	// ErrStreamTruncated indicates the SSE stream terminated without [DONE].
	ErrStreamTruncated = errors.New("llama-server stream ended before [DONE]")
)

const (
	defaultMetadataTimeout = 10 * time.Second
	maxSSELineBytes        = 4 << 20
	maxErrorBodyBytes      = 64 << 10
	maxMetadataBodyBytes   = 4 << 20
)

// HealthStatus summarizes GET /health from llama-server.
type HealthStatus struct {
	OK         bool   `json:"ok"`
	Status     string `json:"status"`
	StatusCode int    `json:"status_code"`
}

// ModelInfo describes one entry from GET /v1/models.
type ModelInfo struct {
	ID           string  `json:"id"`
	OwnedBy      string  `json:"owned_by,omitempty"`
	Params       float64 `json:"params,omitempty"`
	ContextTrain int     `json:"context_train,omitempty"`
}

// ServerProps describes selected fields from GET /props.
type ServerProps struct {
	ModelPath     string `json:"model_path,omitempty"`
	TotalSlots    int    `json:"total_slots,omitempty"`
	ContextTokens int    `json:"context_tokens,omitempty"`
}

// Usage captures accurate prompt, completion, and cached token accounting.
type Usage struct {
	PromptTokens       int64 `json:"prompt_tokens"`
	CompletionTokens   int64 `json:"completion_tokens"`
	TotalTokens        int64 `json:"total_tokens"`
	CachedPromptTokens int64 `json:"cached_prompt_tokens"`
}

// ChatRequest is one inference request dispatched to llama-server.
type ChatRequest struct {
	Body            []byte
	Stream          bool
	MaxOutputTokens *int
	ModelOverride   string
}

// StreamChunk is one OpenAI-compatible SSE chunk emitted during streaming.
type StreamChunk struct {
	// Data is the formatted SSE payload ("data: <json>\n\n").
	Data string
}

// ChatResult is the completed result of a streaming or non-streaming call.
type ChatResult struct {
	Usage        Usage
	FinishReason string
	TPS          float64
	// RawBody holds the full OpenAI chat.completion JSON for non-streaming calls.
	RawBody []byte
}

// Client communicates with a local llama-server over HTTP/SSE.
type Client struct {
	baseURL         string
	httpClient      *http.Client
	metadataTimeout time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient overrides the underlying *http.Client (useful for tests).
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithMetadataTimeout overrides the timeout for /health, /v1/models, and /props.
func WithMetadataTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.metadataTimeout = d
		}
	}
}

// NewClient constructs a Client targeting baseURL (e.g. "http://127.0.0.1:8080").
func NewClient(baseURL string, opts ...Option) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid llama-server URL %q", baseURL)
	}
	c := &Client{
		baseURL: strings.TrimRight(u.String(), "/"),
		httpClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{Proxy: nil},
		},
		metadataTimeout: defaultMetadataTimeout,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// BaseURL returns the normalized base URL of the llama-server.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// Health calls GET /health and reports whether llama-server is ready.
func (c *Client) Health(ctx context.Context) (*HealthStatus, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.metadataTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	var parsed struct {
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)

	statusStr := strings.TrimSpace(parsed.Status)
	if statusStr == "" && parsed.Error != nil {
		statusStr = strings.TrimSpace(parsed.Error.Message)
	}
	if statusStr == "" {
		statusStr = http.StatusText(resp.StatusCode)
	}

	hs := &HealthStatus{
		OK:         resp.StatusCode == http.StatusOK && (parsed.Status == "" || strings.EqualFold(parsed.Status, "ok")),
		Status:     statusStr,
		StatusCode: resp.StatusCode,
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return hs, ErrServerLoading
	}
	if resp.StatusCode != http.StatusOK {
		return hs, fmt.Errorf("llama-server /health status %d: %s", resp.StatusCode, statusStr)
	}
	return hs, nil
}

// Models calls GET /v1/models and returns the models served by llama-server.
func (c *Client) Models(ctx context.Context) ([]ModelInfo, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.metadataTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusServiceUnavailable {
		return nil, ErrServerLoading
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("llama-server /v1/models status %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
			Meta    struct {
				Params       float64 `json:"n_params"`
				ContextTrain int     `json:"n_ctx_train"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataBodyBytes)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode /v1/models: %w", err)
	}
	models := make([]ModelInfo, 0, len(payload.Data))
	for _, entry := range payload.Data {
		models = append(models, ModelInfo{
			ID:           entry.ID,
			OwnedBy:      entry.OwnedBy,
			Params:       entry.Meta.Params,
			ContextTrain: entry.Meta.ContextTrain,
		})
	}
	return models, nil
}

// Props calls GET /props to inspect slots and n_ctx on llama-server.
func (c *Client) Props(ctx context.Context) (*ServerProps, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.metadataTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL+"/props", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("llama-server /props status %d", resp.StatusCode)
	}
	var raw struct {
		ModelPath  string `json:"model_path"`
		TotalSlots int    `json:"total_slots"`
		Defaults   struct {
			ContextTokens int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataBodyBytes)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode /props: %w", err)
	}
	return &ServerProps{
		ModelPath:     raw.ModelPath,
		TotalSlots:    raw.TotalSlots,
		ContextTokens: raw.Defaults.ContextTokens,
	}, nil
}

// ChatCompletion executes POST /v1/chat/completions in streaming or non-streaming mode.
// When req.Stream is true, onChunk is invoked for each SSE event in order.
// Context cancellation is propagated immediately to the HTTP request and stream reader.
func (c *Client) ChatCompletion(ctx context.Context, req ChatRequest, onChunk func(StreamChunk) error) (*ChatResult, error) {
	payload, err := prepareRequestBody(req)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Ensure blocked reads unblock promptly when ctx is cancelled.
	stopClose := context.AfterFunc(ctx, func() {
		_ = resp.Body.Close()
	})
	defer stopClose()

	if resp.StatusCode != http.StatusOK {
		return nil, classifyErrorResponse(resp)
	}

	if req.Stream {
		return c.readStream(ctx, resp.Body, onChunk)
	}
	return c.readNonStream(ctx, resp.Body)
}

func prepareRequestBody(req ChatRequest) ([]byte, error) {
	var body map[string]any
	dec := json.NewDecoder(bytes.NewReader(req.Body))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return nil, fmt.Errorf("invalid chat request JSON: %w", err)
	}
	if body == nil {
		return nil, errors.New("chat request JSON must be an object")
	}

	if req.ModelOverride != "" {
		body["model"] = req.ModelOverride
	}

	// Normalize max_completion_tokens -> max_tokens and enforce coordinator cap.
	if body["max_tokens"] == nil && body["max_completion_tokens"] != nil {
		body["max_tokens"] = body["max_completion_tokens"]
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		capTokens := *req.MaxOutputTokens
		asked, err := strconv.ParseFloat(fmt.Sprint(body["max_tokens"]), 64)
		if err != nil || !(asked >= 1) || asked > float64(capTokens) {
			body["max_tokens"] = capTokens
		} else {
			body["max_tokens"] = int(math.Floor(asked))
		}
	}

	body["stream"] = req.Stream
	if req.Stream {
		streamOpts, _ := body["stream_options"].(map[string]any)
		if streamOpts == nil {
			streamOpts = map[string]any{}
		}
		streamOpts["include_usage"] = true
		body["stream_options"] = streamOpts
	} else {
		delete(body, "stream_options")
	}

	return json.Marshal(body)
}

func classifyErrorResponse(resp *http.Response) error {
	if resp.StatusCode == http.StatusServiceUnavailable {
		return ErrServerLoading
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	lower := strings.ToLower(string(msg))
	for _, needle := range []string{"exceed_context_size_error", "context_length_exceeded", "context length"} {
		if strings.Contains(lower, needle) {
			return fmt.Errorf("%w: %s", ErrContextExceeded, strings.TrimSpace(string(msg)))
		}
	}
	return fmt.Errorf("llama-server status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
}

type rawUsage struct {
	PromptTokens       int64 `json:"prompt_tokens"`
	CompletionTokens   int64 `json:"completion_tokens"`
	TotalTokens        int64 `json:"total_tokens"`
	CachedPromptTokens int64 `json:"cached_prompt_tokens"`
	Details            *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type rawTimings struct {
	PromptTokens     int64   `json:"prompt_n"`
	CompletionTokens int64   `json:"predicted_n"`
	CacheTokens      int64   `json:"cache_n"`
	TPS              float64 `json:"predicted_per_second"`
}

func (c *Client) readStream(ctx context.Context, body io.Reader, onChunk func(StreamChunk) error) (*ChatResult, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxSSELineBytes)

	result := &ChatResult{}
	sawDone := false

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		line := scanner.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var parsed struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage   *rawUsage   `json:"usage"`
			Timings *rawTimings `json:"timings"`
			Error   any         `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &parsed); err != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			return result, fmt.Errorf("parse SSE chunk: %w", err)
		}
		if parsed.Error != nil {
			if errMap, ok := parsed.Error.(map[string]any); ok {
				if code, _ := errMap["code"].(string); code == "context_length_exceeded" || code == "exceed_context_size_error" {
					return result, ErrContextExceeded
				}
			}
			return result, fmt.Errorf("llama-server stream error: %v", parsed.Error)
		}

		for _, ch := range parsed.Choices {
			if ch.FinishReason != "" {
				result.FinishReason = ch.FinishReason
			}
		}
		applyUsageAndTimings(&result.Usage, &result.TPS, parsed.Usage, parsed.Timings)

		if onChunk != nil {
			sanitized, err := stripInternalFields(data)
			if err != nil {
				return result, err
			}
			if err := onChunk(StreamChunk{Data: "data: " + sanitized + "\n\n"}); err != nil {
				return result, err
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := scanner.Err(); err != nil {
		return result, fmt.Errorf("read SSE stream: %w", err)
	}
	if !sawDone {
		return result, ErrStreamTruncated
	}
	finalizeUsage(&result.Usage)
	return result, nil
}

func (c *Client) readNonStream(ctx context.Context, body io.Reader) (*ChatResult, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxSSELineBytes))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("read completion body: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage   *rawUsage   `json:"usage"`
		Timings *rawTimings `json:"timings"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse completion body: %w", err)
	}

	result := &ChatResult{RawBody: raw}
	for _, ch := range parsed.Choices {
		if ch.FinishReason != "" {
			result.FinishReason = ch.FinishReason
		}
	}
	applyUsageAndTimings(&result.Usage, &result.TPS, parsed.Usage, parsed.Timings)
	finalizeUsage(&result.Usage)

	if sanitized, err := stripInternalFields(string(raw)); err == nil {
		result.RawBody = []byte(sanitized)
	}
	return result, nil
}

func applyUsageAndTimings(u *Usage, tps *float64, usage *rawUsage, timings *rawTimings) {
	if timings != nil {
		if timings.PromptTokens > 0 && u.PromptTokens == 0 {
			u.PromptTokens = timings.PromptTokens + timings.CacheTokens
		}
		if timings.CompletionTokens > 0 && u.CompletionTokens == 0 {
			u.CompletionTokens = timings.CompletionTokens
		}
		if timings.CacheTokens > 0 && u.CachedPromptTokens == 0 {
			u.CachedPromptTokens = timings.CacheTokens
		}
		if timings.TPS > 0 {
			*tps = timings.TPS
		}
	}
	if usage != nil {
		if usage.PromptTokens > 0 {
			u.PromptTokens = usage.PromptTokens
		}
		if usage.CompletionTokens > 0 {
			u.CompletionTokens = usage.CompletionTokens
		}
		if usage.TotalTokens > 0 {
			u.TotalTokens = usage.TotalTokens
		}
		if usage.Details != nil && usage.Details.CachedTokens > 0 {
			u.CachedPromptTokens = usage.Details.CachedTokens
		} else if usage.CachedPromptTokens > 0 {
			u.CachedPromptTokens = usage.CachedPromptTokens
		}
	}
}

func finalizeUsage(u *Usage) {
	if u.CachedPromptTokens > u.PromptTokens && u.PromptTokens > 0 {
		u.CachedPromptTokens = u.PromptTokens
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
}

func stripInternalFields(raw string) (string, error) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return "", err
	}
	delete(obj, "timings")
	delete(obj, "timings_per_token")
	b, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
