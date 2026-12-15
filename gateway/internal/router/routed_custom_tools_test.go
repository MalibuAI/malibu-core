package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestRoutedChatCustomToolEmulation(t *testing.T) {
	var mu sync.Mutex
	var captured []map[string]any
	var sseScenario string

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		captured = append(captured, req)
		curScenario := sseScenario
		mu.Unlock()

		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			switch curScenario {
			case "mixed_priming_and_split":
				// Interleaves:
				// - tool_call index 0: split priming (id+type first, then function name "read_file" + args)
				// - tool_call index 1: split priming + sibling content + chunked JSON {"input":"*** Begin Patch\n"} for "apply_patch"
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl_mix","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","content":"Checking ","reasoning_content":"Think ","tool_calls":[{"index":0,"id":"call_fn_0","type":"function"},{"index":1,"id":"call_cst_1","type":"function"}]},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl_mix","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"content":"files.","tool_calls":[{"index":0,"function":{"name":"read_file","arguments":"{\"path\":"}},{"index":1,"function":{"name":"apply_patch","arguments":"{\"in"}}]},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl_mix","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}},{"index":1,"function":{"arguments":"put\":\"*** Begin Patch\\n+ok\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}` + "\n\n" +
						"data: [DONE]\n\n",
				))
			case "no_finish_reason_eof":
				// Upstream ends at [DONE] without an explicit finish_reason chunk.
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl_nodone","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_eof_1","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"eof-patch\"}"}}]},"finish_reason":null}]}` + "\n\n" +
						"data: [DONE]\n\n",
				))
			default:
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl_emul","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_resp_1","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"resp-patch\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
						"data: [DONE]\n\n",
				))
			}
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl_custom_emul_ns",
			"object":  "chat.completion",
			"created": 1796000100,
			"model":   "openai/gpt-6.2-astra",
			"choices": []any{map[string]any{
				"index":         0,
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []any{
						map[string]any{
							"id":   "call_fn_keep",
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"main.go"}`,
							},
						},
						map[string]any{
							"id":   "call_patch_1",
							"type": "function",
							"function": map[string]any{
								"name":      "apply_patch",
								"arguments": `{"input":"*** Begin Patch\n+hi\n*** End Patch"}`,
							},
						},
					},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 15, "completion_tokens": 7, "total_tokens": 22},
		})
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"models": []any{}})
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_emul_1", AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: config.NormalizeModelKey(req.Model),
				Funding: "prepaid", Day: "2026-12-15", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	customOff := false
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "openai/gpt-6.2-astra",
				UpstreamID:      "openai/gpt-6.2-astra",
				MaxOutputTokens: 128000,
				ContextWindow:   400000,
				Tools:           true,
				CustomTools:     &customOff,
				Reasoning:       true,
			},
			{
				ID:              "no-tools-model",
				UpstreamID:      "no-tools-model",
				MaxOutputTokens: 8192,
				ContextWindow:   32768,
				Tools:           false,
				CustomTools:     &customOff,
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-custom-emulation")

	// 1. Non-streaming Chat Completions: mixed function + Cursor-style custom tool, custom tool_choice, and multi-turn history.
	nsBody := `{
		"model":"openai/gpt-6.2-astra",
		"tools":[
			{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}},
			{"type":"custom","custom":{"name":"apply_patch","description":"Apply a unified patch","format":{"type":"grammar","syntax":"lark","definition":"start: WORD"}}}
		],
		"tool_choice":{"type":"custom","custom":{"name":"apply_patch"}},
		"messages":[
			{"role":"user","content":"patch a.go"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_hist_1","type":"custom","custom":{"name":"apply_patch","input":"old patch"}}]},
			{"role":"tool","tool_call_id":"call_hist_1","content":"applied"}
		]
	}`
	nsRec := postChat(t, h, key, nsBody, nil)
	if nsRec.Code != http.StatusOK {
		t.Fatalf("non-stream emulated custom tool failed: status=%d body=%s", nsRec.Code, nsRec.Body.String())
	}

	mu.Lock()
	upReq := captured[0]
	mu.Unlock()
	upTools := upReq["tools"].([]any)
	if len(upTools) != 2 {
		t.Fatalf("expected 2 upstream tools, got %d", len(upTools))
	}
	t1 := upTools[1].(map[string]any)
	if t1["type"] != "function" {
		t.Fatalf("expected emulated custom tool sent upstream as function, got %#v", t1)
	}
	fn1 := t1["function"].(map[string]any)
	if fn1["name"] != "apply_patch" || !strings.Contains(fn1["description"].(string), "start: WORD") {
		t.Fatalf("emulated function missing name or grammar description: %#v", fn1)
	}
	upChoice := upReq["tool_choice"].(map[string]any)
	if upChoice["type"] != "function" || upChoice["function"].(map[string]any)["name"] != "apply_patch" {
		t.Fatalf("expected custom tool_choice rewritten to function, got %#v", upChoice)
	}
	upMsgs := upReq["messages"].([]any)
	histTC := upMsgs[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if histTC["type"] != "function" || histTC["custom"] != nil {
		t.Fatalf("expected history custom tool_call rewritten to function, got %#v", histTC)
	}
	if !strings.Contains(histTC["function"].(map[string]any)["arguments"].(string), "old patch") {
		t.Fatalf("history function arguments missing input: %#v", histTC)
	}

	var nsOut map[string]any
	if err := json.Unmarshal(nsRec.Body.Bytes(), &nsOut); err != nil {
		t.Fatalf("decode non-stream response: %v", err)
	}
	outTCs := nsOut["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)
	if len(outTCs) != 2 {
		t.Fatalf("expected 2 tool_calls in response, got %d", len(outTCs))
	}
	if outTCs[0].(map[string]any)["type"] != "function" {
		t.Fatalf("expected normal function tool preserved, got %#v", outTCs[0])
	}
	customOut := outTCs[1].(map[string]any)
	if customOut["type"] != "custom" || customOut["function"] != nil {
		t.Fatalf("expected emulated custom tool_call rewritten to custom, got %#v", customOut)
	}
	if customOut["custom"].(map[string]any)["name"] != "apply_patch" ||
		customOut["custom"].(map[string]any)["input"] != "*** Begin Patch\n+hi\n*** End Patch" {
		t.Fatalf("unexpected custom tool_call payload: %#v", customOut)
	}

	// 2. Streaming SSE Chat Completions: mixed priming + chunked custom tool + sibling content/reasoning.
	mu.Lock()
	sseScenario = "mixed_priming_and_split"
	mu.Unlock()
	streamBody := `{
		"model":"openai/gpt-6.2-astra",
		"stream":true,
		"tools":[
			{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}},
			{"type":"custom","custom":{"name":"apply_patch"}}
		],
		"messages":[{"role":"user","content":"check and patch"}]
	}`
	streamRec := postChat(t, h, key, streamBody, nil)
	if streamRec.Code != http.StatusOK {
		t.Fatalf("stream emulated custom tool failed: status=%d body=%s", streamRec.Code, streamRec.Body.String())
	}
	sse := streamRec.Body.String()
	if !strings.Contains(sse, `"content":"Checking "`) || !strings.Contains(sse, `"reasoning_content":"Think "`) {
		t.Fatalf("expected sibling content and reasoning preserved in stream:\n%s", sse)
	}
	if !strings.Contains(sse, `"name":"read_file"`) || !strings.Contains(sse, `"id":"call_fn_0"`) {
		t.Fatalf("expected normal function priming+name preserved in stream:\n%s", sse)
	}
	if strings.Contains(sse, `"name":"apply_patch"`) && !strings.Contains(sse, `"type":"custom"`) {
		t.Fatalf("emulated custom tool leaked as raw function in stream:\n%s", sse)
	}
	if !strings.Contains(sse, `"type":"custom"`) || !strings.Contains(sse, `"id":"call_cst_1"`) ||
		!strings.Contains(sse, `"input":"*** Begin Patch\n+ok"`) {
		t.Fatalf("expected completed custom tool_call delta in stream:\n%s", sse)
	}

	// 2b. Stream closing at [DONE] without explicit finish_reason still flushes custom tool_call.
	mu.Lock()
	sseScenario = "no_finish_reason_eof"
	mu.Unlock()
	streamNoFinishRec := postChat(t, h, key, `{
		"model":"openai/gpt-6.2-astra",
		"stream":true,
		"tools":[{"type":"custom","custom":{"name":"apply_patch"}}],
		"messages":[{"role":"user","content":"patch"}]
	}`, nil)
	if streamNoFinishRec.Code != http.StatusOK {
		t.Fatalf("stream no finish_reason failed: status=%d body=%s", streamNoFinishRec.Code, streamNoFinishRec.Body.String())
	}
	if !strings.Contains(streamNoFinishRec.Body.String(), `"type":"custom"`) ||
		!strings.Contains(streamNoFinishRec.Body.String(), `"input":"eof-patch"`) {
		t.Fatalf("expected flush at [DONE] to emit custom tool_call:\n%s", streamNoFinishRec.Body.String())
	}

	// 3. Routes with tools:false still return 400 unsupported_tool_type.
	noToolsRec := postChat(t, h, key, `{
		"model":"no-tools-model",
		"tools":[{"type":"custom","custom":{"name":"apply_patch"}}],
		"messages":[{"role":"user","content":"hi"}]
	}`, nil)
	if noToolsRec.Code != http.StatusBadRequest || !strings.Contains(noToolsRec.Body.String(), `"code":"unsupported_tool_type"`) {
		t.Fatalf("expected 400 unsupported_tool_type on tools:false, got %d %s", noToolsRec.Code, noToolsRec.Body.String())
	}

	// 4. Colliding tool names between function and custom (and mismatched tool_choice) return 400.
	dupRec := postChat(t, h, key, `{
		"model":"openai/gpt-6.2-astra",
		"tools":[
			{"type":"function","function":{"name":"apply_patch","parameters":{"type":"object"}}},
			{"type":"custom","custom":{"name":"apply_patch"}}
		],
		"messages":[{"role":"user","content":"hi"}]
	}`, nil)
	if dupRec.Code != http.StatusBadRequest || !strings.Contains(dupRec.Body.String(), `"code":"invalid_tools"`) {
		t.Fatalf("expected 400 invalid_tools on duplicate function/custom name, got %d %s", dupRec.Code, dupRec.Body.String())
	}
	badChoiceRec := postChat(t, h, key, `{
		"model":"openai/gpt-6.2-astra",
		"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],
		"tool_choice":{"type":"custom","custom":{"name":"read_file"}},
		"messages":[{"role":"user","content":"hi"}]
	}`, nil)
	if badChoiceRec.Code != http.StatusBadRequest || !strings.Contains(badChoiceRec.Body.String(), `"code":"invalid_tool_choice"`) {
		t.Fatalf("expected 400 invalid_tool_choice when custom tool_choice targets function tool, got %d %s", badChoiceRec.Code, badChoiceRec.Body.String())
	}
	badFnChoiceRec := postChat(t, h, key, `{
		"model":"openai/gpt-6.2-astra",
		"tools":[{"type":"custom","custom":{"name":"apply_patch"}}],
		"tool_choice":{"type":"function","function":{"name":"apply_patch"}},
		"messages":[{"role":"user","content":"hi"}]
	}`, nil)
	if badFnChoiceRec.Code != http.StatusBadRequest || !strings.Contains(badFnChoiceRec.Body.String(), `"code":"invalid_tool_choice"`) {
		t.Fatalf("expected 400 invalid_tool_choice when function tool_choice targets custom tool, got %d %s", badFnChoiceRec.Code, badFnChoiceRec.Body.String())
	}

	// 5. Regression: POST /v1/responses on openai/gpt-6.2-astra still translates without double-emulation.
	mu.Lock()
	sseScenario = "responses_default"
	mu.Unlock()
	respRec := postResponses(t, h, key, `{
		"model":"openai/gpt-6.2-astra",
		"store":false,
		"tools":[{"type":"custom","name":"apply_patch","description":"Patch tool"}],
		"tool_choice":{"type":"custom","name":"apply_patch"},
		"input":"apply"
	}`, nil)
	if respRec.Code != http.StatusOK {
		t.Fatalf("responses regression failed: status=%d body=%s", respRec.Code, respRec.Body.String())
	}
	var respOut map[string]any
	if err := json.Unmarshal(respRec.Body.Bytes(), &respOut); err != nil {
		t.Fatalf("decode responses body: %v", err)
	}
	item1 := respOut["output"].([]any)[1].(map[string]any)
	if item1["type"] != "custom_tool_call" || item1["name"] != "apply_patch" || item1["input"] != "*** Begin Patch\n+hi\n*** End Patch" {
		t.Fatalf("responses custom_tool_call regression: %#v", item1)
	}
}

func TestRoutedCustomToolStreamFilterSplitNamesAndEdgeCases(t *testing.T) {
	// 1. Split function.name across SSE chunks ("apply_" then "patch") + prefix-sharing
	// normal function tool ("apply") must both resolve accurately.
	filter := newRoutedCustomToolStreamFilter(map[string]bool{"apply_patch": true}, routedMaxStreamBytes)
	var emitted [][]byte
	feed := func(raw string) {
		chunks, err := filter.ProcessChunk([]byte(raw))
		if err != nil {
			t.Fatalf("ProcessChunk error on %s: %v", raw, err)
		}
		emitted = append(emitted, chunks...)
	}
	// Chunk 1: prefix "apply" for tool 0 (ambiguous) and split "apply_" for tool 1 (ambiguous).
	feed(`{"id":"c1","model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_fn","type":"function","function":{"name":"apply","arguments":""}},{"index":1,"id":"call_cust","type":"function","function":{"name":"apply_","arguments":""}}]},"finish_reason":null}]}`)
	// Chunk 2: tool 0 receives arguments (resolves "apply" as passthrough); tool 1 receives second name half "patch" (resolves as emulated custom).
	feed(`{"id":"c1","model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"k\":1}"}},{"index":1,"function":{"name":"patch","arguments":"{\"input\":\"done\"}"}}]},"finish_reason":"tool_calls"}]}`)
	flushed, err := filter.Flush()
	if err != nil {
		t.Fatalf("Flush error: %v", err)
	}
	emitted = append(emitted, flushed...)

	joined := make([]string, len(emitted))
	for i, c := range emitted {
		joined[i] = string(c)
	}
	all := strings.Join(joined, "\n")
	if !strings.Contains(all, `"name":"apply"`) || !strings.Contains(all, `"arguments":"{\"k\":1}"`) {
		t.Fatalf("normal prefix-colliding function tool lost or corrupted:\n%s", all)
	}
	if !strings.Contains(all, `"type":"custom"`) || !strings.Contains(all, `"name":"apply_patch"`) || !strings.Contains(all, `"input":"done"`) {
		t.Fatalf("split-name custom tool not emulated cleanly:\n%s", all)
	}
	if strings.Contains(all, `"name":"apply_"`) {
		t.Fatalf("split custom tool name prefix leaked raw:\n%s", all)
	}
	// Chronological order check on same-chunk role/passthrough + custom tool + finish_reason:
	// role/passthrough appears before emulated custom tool call, which appears before finish_reason.
	rolePos := strings.Index(all, `"role":"assistant"`)
	customPos := strings.Index(all, `"type":"custom"`)
	finishPos := strings.Index(all, `"finish_reason":"tool_calls"`)
	if rolePos < 0 || customPos < 0 || finishPos < 0 || !(rolePos < customPos && customPos < finishPos) {
		t.Fatalf("unexpected chunk ordering role=%d custom=%d finish=%d:\n%s", rolePos, customPos, finishPos, all)
	}

	// 2. Single-chunk role+content+emulated custom tool+finish_reason preserves chronological order.
	singleChunkFilter := newRoutedCustomToolStreamFilter(map[string]bool{"apply_patch": true}, routedMaxStreamBytes)
	singleChunks, err := singleChunkFilter.ProcessChunk([]byte(`{"id":"c3","model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","content":"Applying","tool_calls":[{"index":0,"id":"call_one","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"one-shot\"}"}}]},"finish_reason":"tool_calls"}]}`))
	if err != nil {
		t.Fatalf("singleChunk ProcessChunk error: %v", err)
	}
	if len(singleChunks) != 3 {
		t.Fatalf("expected 3 chronological chunks (delta, custom tool, finish_reason), got %d", len(singleChunks))
	}
	if !strings.Contains(string(singleChunks[0]), `"content":"Applying"`) ||
		!strings.Contains(string(singleChunks[1]), `"type":"custom"`) ||
		!strings.Contains(string(singleChunks[2]), `"finish_reason":"tool_calls"`) {
		t.Fatalf("unexpected chronological chunk order:\n0: %s\n1: %s\n2: %s", singleChunks[0], singleChunks[1], singleChunks[2])
	}

	// 3. Standalone usage chunk without finish_reason flushes custom tool before usage.
	usageFilter := newRoutedCustomToolStreamFilter(map[string]bool{"apply_patch": true}, routedMaxStreamBytes)
	if _, err := usageFilter.ProcessChunk([]byte(`{"id":"c4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_u","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"u\"}"}}]},"finish_reason":null}]}`)); err != nil {
		t.Fatalf("usageFilter chunk 1 error: %v", err)
	}
	uOut, err := usageFilter.ProcessChunk([]byte(`{"id":"c4","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
	if err != nil {
		t.Fatalf("usageFilter chunk 2 error: %v", err)
	}
	if len(uOut) != 2 || !strings.Contains(string(uOut[0]), `"type":"custom"`) || !strings.Contains(string(uOut[1]), `"usage":`) {
		t.Fatalf("expected custom tool flushed before standalone usage chunk, got %q", uOut)
	}

	// 4. Split function.name where a normal function ("search_files") starts with an emulated
	// custom tool's name ("search") stays Passthrough instead of misclassifying on Chunk 1.
	prefixFnFilter := newRoutedCustomToolStreamFilter(map[string]bool{"search": true}, routedMaxStreamBytes)
	c1, err := prefixFnFilter.ProcessChunk([]byte(`{"id":"c5","model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_sf","type":"function","function":{"name":"search","arguments":""}}]},"finish_reason":null}]}`))
	if err != nil {
		t.Fatalf("prefixFnFilter chunk 1 error: %v", err)
	}
	c2, err := prefixFnFilter.ProcessChunk([]byte(`{"id":"c5","model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"_files","arguments":"{\"q\":\"foo\"}"}}]},"finish_reason":"tool_calls"}]}`))
	if err != nil {
		t.Fatalf("prefixFnFilter chunk 2 error: %v", err)
	}
	cFlush, err := prefixFnFilter.Flush()
	if err != nil {
		t.Fatalf("prefixFnFilter Flush error: %v", err)
	}
	var prefixOut []string
	for _, b := range append(append(c1, c2...), cFlush...) {
		prefixOut = append(prefixOut, string(b))
	}
	prefixAll := strings.Join(prefixOut, "\n")
	if strings.Contains(prefixAll, `"type":"custom"`) {
		t.Fatalf("normal split function search_files misclassified as custom:\n%s", prefixAll)
	}
	if !strings.Contains(prefixAll, `"name":"search"`) || !strings.Contains(prefixAll, `"name":"_files"`) || !strings.Contains(prefixAll, `"arguments":"{\"q\":\"foo\"}"`) {
		t.Fatalf("normal split function search_files lost chunks:\n%s", prefixAll)
	}

	// 5. Empty-arg emulated custom tool resolves cleanly at finish_reason.
	emptyArgFilter := newRoutedCustomToolStreamFilter(map[string]bool{"search": true}, routedMaxStreamBytes)
	e1, err := emptyArgFilter.ProcessChunk([]byte(`{"id":"c6","model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_se","type":"function","function":{"name":"search","arguments":""}}]},"finish_reason":"tool_calls"}]}`))
	if err != nil {
		t.Fatalf("emptyArgFilter chunk 1 error: %v", err)
	}
	if len(e1) != 2 || !strings.Contains(string(e1[0]), `"type":"custom"`) || !strings.Contains(string(e1[0]), `"name":"search"`) {
		t.Fatalf("expected empty-arg custom tool emitted cleanly before finish_reason, got %q", e1)
	}

	// 6. Buffer overflow triggers errRoutedStreamByteCap cleanly.
	smallFilter := newRoutedCustomToolStreamFilter(map[string]bool{"apply_patch": true}, 64)
	if _, err := smallFilter.ProcessChunk([]byte(`{"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"apply_patch","arguments":"` + strings.Repeat("x", 100) + `"}}]},"finish_reason":null}]}`)); err != errRoutedStreamByteCap {
		t.Fatalf("expected errRoutedStreamByteCap, got %v", err)
	}
}
