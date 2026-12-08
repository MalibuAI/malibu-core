package llamaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealthAndModelsAndProps(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen2.5-32b-instruct","owned_by":"llamacpp","meta":{"n_params":32500000000,"n_ctx_train":131072}}]}`))
	})
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model_path":"/models/qwen.gguf","total_slots":4,"default_generation_settings":{"n_ctx":32768}}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	hs, err := c.Health(context.Background())
	if err != nil || !hs.OK || hs.Status != "ok" {
		t.Fatalf("Health() = %+v, %v", hs, err)
	}

	models, err := c.Models(context.Background())
	if err != nil {
		t.Fatalf("Models() error = %v", err)
	}
	if len(models) != 1 || models[0].ID != "qwen2.5-32b-instruct" || models[0].ContextTrain != 131072 {
		t.Fatalf("Models() = %+v", models)
	}

	props, err := c.Props(context.Background())
	if err != nil {
		t.Fatalf("Props() error = %v", err)
	}
	if props.TotalSlots != 4 || props.ContextTokens != 32768 {
		t.Fatalf("Props() = %+v", props)
	}
}

func TestHealthLoadingReturnsErrServerLoading(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"Loading model"}}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	hs, err := c.Health(context.Background())
	if !errors.Is(err, ErrServerLoading) {
		t.Fatalf("Health() err = %v, want ErrServerLoading", err)
	}
	if hs == nil || hs.OK {
		t.Fatalf("Health() status = %+v, want OK=false", hs)
	}
}

func TestChatCompletionStreamingWithUsageAndCachedTokens(t *testing.T) {
	var receivedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&receivedBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		events := []string{
			`{"id":"cmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"}}]}`,
			`{"id":"cmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}],"timings":{"predicted_per_second":84.5,"prompt_n":10,"predicted_n":2,"cache_n":40}}`,
			`{"id":"cmpl-1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52,"prompt_tokens_details":{"cached_tokens":40}}}`,
		}
		for _, ev := range events {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	capTokens := 128
	var chunks []string
	res, err := c.ChatCompletion(context.Background(), ChatRequest{
		Body:            []byte(`{"model":"qwen","messages":[{"role":"user","content":"hi"}],"max_tokens":512}`),
		Stream:          true,
		MaxOutputTokens: &capTokens,
	}, func(ch StreamChunk) error {
		chunks = append(chunks, ch.Data)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatCompletion(stream) error = %v", err)
	}

	if got, _ := receivedBody["max_tokens"].(float64); got != 128 {
		t.Fatalf("forwarded max_tokens = %v, want 128", receivedBody["max_tokens"])
	}
	if streamFlag, _ := receivedBody["stream"].(bool); !streamFlag {
		t.Fatalf("forwarded stream = %v, want true", receivedBody["stream"])
	}
	if perTok, _ := receivedBody["timings_per_token"].(bool); !perTok {
		t.Fatalf("forwarded timings_per_token = %v, want true", receivedBody["timings_per_token"])
	}
	if len(chunks) != 3 {
		t.Fatalf("len(chunks) = %d, want 3", len(chunks))
	}
	if strings.Contains(chunks[1], `"timings"`) {
		t.Fatalf("chunk leaked internal timings field: %s", chunks[1])
	}
	if res.FinishReason != "stop" {
		t.Fatalf("FinishReason = %q, want stop", res.FinishReason)
	}
	if res.Usage.PromptTokens != 50 || res.Usage.CompletionTokens != 2 || res.Usage.CachedPromptTokens != 40 || res.Usage.TotalTokens != 52 {
		t.Fatalf("Usage = %+v, want prompt=50 completion=2 cached=40 total=52", res.Usage)
	}
	if res.TPS != 84.5 {
		t.Fatalf("TPS = %v, want 84.5", res.TPS)
	}
	if res.Content != "Hello world" {
		t.Fatalf("Content = %q, want %q", res.Content, "Hello world")
	}
	if prefix := res.DeliveredPrefix(11); prefix == nil || prefix.Content != "Hello world" || prefix.Usage.CompletionTokens != 2 {
		t.Fatalf("DeliveredPrefix(11) = %+v", prefix)
	}
	if prefix := res.DeliveredPrefix(5); prefix != nil {
		t.Fatalf("DeliveredPrefix(5) without mark = %+v, want nil", prefix)
	}
}

func TestChatCompletionNonStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"cmpl-2",
			"object":"chat.completion",
			"choices":[{"index":0,"message":{"role":"assistant","content":"42"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25,"prompt_tokens_details":{"cached_tokens":12}},
			"timings":{"predicted_per_second":62.0}
		}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	res, err := c.ChatCompletion(context.Background(), ChatRequest{
		Body:   []byte(`{"model":"qwen","messages":[{"role":"user","content":"answer"}]}`),
		Stream: false,
	}, nil)
	if err != nil {
		t.Fatalf("ChatCompletion(non-stream) error = %v", err)
	}
	if res.Usage.PromptTokens != 20 || res.Usage.CompletionTokens != 5 || res.Usage.CachedPromptTokens != 12 {
		t.Fatalf("Usage = %+v", res.Usage)
	}
	if strings.Contains(string(res.RawBody), `"timings"`) {
		t.Fatalf("RawBody should strip internal timings: %s", string(res.RawBody))
	}
	if res.Content != "42" {
		t.Fatalf("Content = %q, want %q", res.Content, "42")
	}
}

func TestChatCompletionStreamingToolCallsAndMarks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-tc\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_\",\"arguments\":\"{\\\"x\\\":\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-tc\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"weather\",\"arguments\":\"1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-tc\",\"choices\":[],\"usage\":{\"prompt_tokens\":14,\"completion_tokens\":6,\"total_tokens\":20}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	res, err := c.ChatCompletion(context.Background(), ChatRequest{
		Body:   []byte(`{"model":"qwen","messages":[{"role":"user","content":"weather"}]}`),
		Stream: true,
	}, func(StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("ChatCompletion() error = %v", err)
	}
	if res.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q, want tool_calls", res.FinishReason)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "call_1" || res.ToolCalls[0].Name != "get_weather" || res.ToolCalls[0].Arguments != `{"x":1}` {
		t.Fatalf("ToolCalls = %+v", res.ToolCalls)
	}
}

func TestChatCompletionContextExceeded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"exceed_context_size_error","message":"request exceeds the available context size"}}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = c.ChatCompletion(context.Background(), ChatRequest{
		Body:   []byte(`{"model":"qwen","messages":[{"role":"user","content":"too long"}]}`),
		Stream: true,
	}, nil)
	if !errors.Is(err, ErrContextExceeded) {
		t.Fatalf("err = %v, want ErrContextExceeded", err)
	}
}

func TestChatCompletionCancellationPropagation(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		<-started
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err = c.ChatCompletion(ctx, ChatRequest{
		Body:   []byte(`{"model":"qwen","messages":[{"role":"user","content":"stream"}]}`),
		Stream: true,
	}, func(StreamChunk) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestChatCompletionStreamingTimingsAdvanceMarksWithoutUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-t\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"One \"}}],\"timings\":{\"prompt_n\":12,\"predicted_n\":1,\"cache_n\":3}}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-t\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"two\"}}],\"timings\":{\"prompt_n\":12,\"predicted_n\":2,\"cache_n\":3}}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-t\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" three\"},\"finish_reason\":\"stop\"}],\"timings\":{\"prompt_n\":12,\"predicted_n\":3,\"cache_n\":3}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	res, err := c.ChatCompletion(context.Background(), ChatRequest{
		Body:   []byte(`{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`),
		Stream: true,
	}, func(StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("ChatCompletion() error = %v", err)
	}
	if len(res.Marks) != 3 {
		t.Fatalf("len(Marks) = %d, want 3", len(res.Marks))
	}
	for i, wantComp := range []int64{1, 2, 3} {
		if res.Marks[i].PromptTokens != 15 || res.Marks[i].CompletionTokens != wantComp {
			t.Fatalf("Marks[%d] = %+v, want prompt=15 completion=%d", i, res.Marks[i], wantComp)
		}
	}
	if res.Usage.TotalTokens != 18 || res.Usage.CachedPromptTokens != 3 {
		t.Fatalf("final Usage = %+v, want total=18 cached=3", res.Usage)
	}
	mid := res.DeliveredPrefix(int64(len("One two")))
	if mid == nil || mid.Usage.CompletionTokens != 2 || mid.Usage.PromptTokens != 15 {
		t.Fatalf("DeliveredPrefix('One two') = %+v, want prompt=15 completion=2", mid)
	}
}
