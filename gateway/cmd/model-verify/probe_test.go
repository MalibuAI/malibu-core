package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "mk_test_secret_value_123456"

type fakeGateway struct {
	promptTokens    int
	visionAnswer    string
	rejectEffort    string
	streamNoUsage   bool
	noToolCalls     bool
	dropCustomTool  bool
	unavailable     bool
	upstreamMessage string
}

func (f *fakeGateway) handler(t *testing.T, model Model) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		caps := model.Capabilities
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
			"id": model.ID, "available": true, "context_length": model.ContextWindow,
			"max_output_tokens": model.MaxOutputTokens, "created": model.Created, "aliases": model.Aliases,
			"capabilities": map[string]any{
				"vision": caps.Vision, "tools": caps.Tools, "custom_tools": caps.CustomTools, "reasoning": caps.Reasoning,
				"reasoning_field": caps.ReasoningField, "response_format": caps.ResponseFormat,
				"supported_reasoning_efforts": caps.SupportedReasoningEfforts,
			},
		}}})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		if effort, _ := body["reasoning_effort"].(string); effort != "" && effort == f.rejectEffort {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"error":{"type":"invalid_request_error","code":"unsupported_reasoning_effort","message":%q}}`, f.upstreamMessage)
			return
		}
		if f.unavailable {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"routed_backend_unavailable","message":"vendor-x down"}}`))
			return
		}
		hasImage := strings.Contains(string(raw), "image_url")
		if hasImage && !model.Capabilities.Vision {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"unsupported_media","message":"no images"}}`))
			return
		}
		usage := map[string]any{"prompt_tokens": f.promptTokens, "completion_tokens": 3, "total_tokens": f.promptTokens + 3}
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":null}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n")
			if !f.streamNoUsage {
				u, _ := json.Marshal(usage)
				_, _ = io.WriteString(w, `data: {"choices":[],"usage":`+string(u)+"}\n\n")
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		msg := map[string]any{"role": "assistant", "content": "ok"}
		if _, ok := body["response_format"]; ok {
			msg["content"] = `{"ok": true}`
		}
		finish := "stop"
		if hasImage {
			msg["content"] = f.visionAnswer
		}
		if _, ok := body["tools"]; ok && !f.noToolCalls {
			tools, _ := body["tools"].([]any)
			first, _ := tools[0].(map[string]any)
			if first["type"] == "custom" && f.dropCustomTool {
				msg["content"] = "hello"
			} else if first["type"] == "custom" {
				msg["tool_calls"] = []any{map[string]any{"id": "c1", "type": "custom", "custom": map[string]any{"name": "emit_text", "input": "hello"}}}
			} else {
				msg["tool_calls"] = []any{map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "get_weather", "arguments": `{"city":"Paris"}`}}}
			}
			finish = "tool_calls"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
			"usage":   usage,
		})
	})
	return mux
}

func probeTestModel(vision, customTools bool) Model {
	return Model{
		ID: "acme/widget-1", DisplayName: "Widget 1", OwnedBy: "acme", Created: 1790000000,
		Aliases: []string{"widget-1"}, ContextWindow: 131072, MaxOutputTokens: 32768,
		TrustTier: trustTierRouted, Status: statusActive,
		Verification: &Verification{VerifiedAt: "2026-12-01T00:00:00Z", ProbeEvidence: "https://github.com/MalibuAI/malibu-core/actions/runs/1"},
		Capabilities: Capabilities{
			Vision: vision, Tools: true, CustomTools: customTools, Reasoning: true,
			SupportedReasoningEfforts: []string{"low", "high"}, ReasoningField: "reasoning_content", ResponseFormat: true,
		},
	}
}

func runFakeProbe(t *testing.T, f *fakeGateway, m Model) probeReport {
	t.Helper()
	srv := httptest.NewServer(f.handler(t, m))
	t.Cleanup(srv.Close)
	base, err := validateAPIBase(srv.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := RunProbes(context.Background(), probeConfig{APIBase: base, APIKey: testKey, Timeout: 10 * time.Second, RetryDelay: time.Millisecond}, []Model{m})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), testKey) || strings.Contains(rep.SummaryMarkdown(), testKey) {
		t.Fatal("probe report leaked the API key")
	}
	return rep
}

func failedChecks(rep probeReport) map[string]string {
	out := map[string]string{}
	for _, m := range rep.Models {
		for _, c := range m.Checks {
			if !c.Pass {
				out[c.Name] = c.Detail
			}
		}
	}
	return out
}

func TestProbesPassAgainstConformingGateway(t *testing.T) {
	for _, vision := range []bool{true, false} {
		f := &fakeGateway{promptTokens: 12, visionAnswer: "Red."}
		rep := runFakeProbe(t, f, probeTestModel(vision, true))
		if rep.Failed() {
			t.Fatalf("vision=%v: unexpected failures %v", vision, failedChecks(rep))
		}
		names := map[string]bool{}
		for _, c := range rep.Models[0].Checks {
			names[c.Name] = true
		}
		for _, want := range []string{"metadata_parity", "chat_basic", "tools_function_call", "custom_tools_passthrough", "reasoning_effort:low", "reasoning_effort:high", "response_format_json", "stream_sse"} {
			if !names[want] {
				t.Fatalf("missing check %q in %v", want, names)
			}
		}
		if vision && !names["vision_red_pixel"] || !vision && !names["vision_rejected"] {
			t.Fatalf("vision=%v: wrong vision check in %v", vision, names)
		}
	}
}

func TestProbesCatchRegressions(t *testing.T) {
	cases := []struct {
		name  string
		f     fakeGateway
		check string
	}{
		{"prompt bloat", fakeGateway{promptTokens: 400, visionAnswer: "red"}, "chat_basic"},
		{"blind vision model", fakeGateway{promptTokens: 12, visionAnswer: "I cannot see the image you provided."}, "vision_red_pixel"},
		{"wrong color", fakeGateway{promptTokens: 12, visionAnswer: "Blue"}, "vision_red_pixel"},
		{"effort rejected", fakeGateway{promptTokens: 12, visionAnswer: "red", rejectEffort: "high", upstreamMessage: "internal-upstream-name exploded"}, "reasoning_effort:high"},
		{"stream without usage", fakeGateway{promptTokens: 12, visionAnswer: "red", streamNoUsage: true}, "stream_sse"},
		{"no tool calls", fakeGateway{promptTokens: 12, visionAnswer: "red", noToolCalls: true}, "tools_function_call"},
	}
	custom := probeTestModel(true, true)
	rep := runFakeProbe(t, &fakeGateway{promptTokens: 12, visionAnswer: "red", dropCustomTool: true}, custom)
	if _, ok := failedChecks(rep)["custom_tools_passthrough"]; !ok || !rep.Failed() {
		t.Fatalf("dropped custom tool must fail: %v", failedChecks(rep))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := runFakeProbe(t, &tc.f, probeTestModel(true, false))
			failed := failedChecks(rep)
			detail, ok := failed[tc.check]
			if !ok || !rep.Failed() {
				t.Fatalf("expected %s to fail, failures: %v", tc.check, failed)
			}
			if strings.Contains(detail, "internal-upstream-name") || strings.Contains(rep.SummaryMarkdown(), "internal-upstream-name") {
				t.Fatalf("raw upstream error message leaked into report: %q", detail)
			}
		})
	}
}

func TestProbeMetadataDriftAndMissingModel(t *testing.T) {
	m := probeTestModel(false, false)
	f := &fakeGateway{promptTokens: 12}
	served := m
	served.ContextWindow = 65536
	srv := httptest.NewServer(f.handler(t, served))
	defer srv.Close()
	base, _ := validateAPIBase(srv.URL + "/v1")
	ghost := m
	ghost.ID = "acme/ghost"
	rep, err := RunProbes(context.Background(), probeConfig{APIBase: base, APIKey: testKey, Timeout: 10 * time.Second, StrictMetadata: true}, []Model{m, ghost})
	if err != nil {
		t.Fatal(err)
	}
	if d := failedChecks(rep)["metadata_parity"]; !strings.Contains(d, "context_window registry=131072 live=65536") {
		t.Fatalf("metadata drift not reported: %q", d)
	}
	if rep.Models[1].Result != resultFail || !strings.Contains(rep.Models[1].Reason, "not listed") {
		t.Fatalf("missing model must fail: %+v", rep.Models[1])
	}
}

func TestProbeSafety(t *testing.T) {
	for _, bad := range []string{"http://api.example.test/v1", "https://u:p@api.example.test/v1", "ftp://x/v1", "https://api.example.test/v1?x=1"} {
		if _, err := validateAPIBase(bad); err == nil {
			t.Errorf("%s must be rejected", bad)
		}
	}
	if _, err := RunProbes(context.Background(), probeConfig{APIBase: "https://api.example.test/v1"}, nil); err == nil {
		t.Error("missing MALIBU_API_KEY must be rejected")
	}

	// The bearer key must never follow a redirect off the API base.
	var leaked atomic.Bool
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer sink.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sink.URL+"/v1/models", http.StatusFound)
	}))
	defer redirector.Close()
	base, _ := validateAPIBase(redirector.URL + "/v1")
	if _, err := RunProbes(context.Background(), probeConfig{APIBase: base, APIKey: testKey, Timeout: 5 * time.Second}, []Model{probeTestModel(false, false)}); err == nil {
		t.Error("redirected /models must fail")
	}
	if leaked.Load() {
		t.Fatal("API key followed a redirect")
	}
}

func TestSelectModels(t *testing.T) {
	reg := &Registry{Models: []Model{
		{ID: "acme/a", Status: statusActive, RelPath: "acme/a.toml"},
		{ID: "acme/b", Status: statusDeprecated, RelPath: "acme/b.toml"},
	}}
	all, _ := selectModels(reg, "")
	if len(all) != 1 || all[0].ID != "acme/a" {
		t.Fatalf("default selection must be active models: %v", all)
	}
	got, err := selectModels(reg, "catalog/models/acme/b.toml,catalog/models/acme/deleted.toml,acme/a,acme/a")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v err %v", got, err)
	}
	if _, err := selectModels(reg, "acme/unknown"); err == nil {
		t.Fatal("unknown id must be rejected")
	}
}

func TestProbeUnavailableRouteIsNotAFailure(t *testing.T) {
	rep := runFakeProbe(t, &fakeGateway{unavailable: true}, probeTestModel(true, false))
	if rep.Failed() || rep.Models[0].Result != resultUnavailable {
		t.Fatalf("capacity outage must be reported as unavailable, got %+v", rep.Models[0])
	}
	if strings.Contains(rep.SummaryMarkdown(), "vendor-x") {
		t.Fatal("upstream message leaked")
	}
}

func TestProbeMetadataDriftAdvisoryUnlessStrict(t *testing.T) {
	m := probeTestModel(false, false)
	served := m
	served.MaxOutputTokens = 1024
	f := &fakeGateway{promptTokens: 12}
	srv := httptest.NewServer(f.handler(t, served))
	defer srv.Close()
	base, _ := validateAPIBase(srv.URL + "/v1")
	for _, strict := range []bool{false, true} {
		rep, err := RunProbes(context.Background(), probeConfig{APIBase: base, APIKey: testKey, Timeout: 10 * time.Second, StrictMetadata: strict}, []Model{m})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Failed() != strict {
			t.Fatalf("strict=%v: Failed()=%v report=%+v", strict, rep.Failed(), rep.Models[0])
		}
	}
}

func TestUnverifiedFailuresAreReportedNotBlocking(t *testing.T) {
	m := probeTestModel(true, false)
	m.Verification = nil
	rep := runFakeProbe(t, &fakeGateway{promptTokens: 400, visionAnswer: "red"}, m)
	if rep.Models[0].Result != resultFail || rep.Models[0].Blocking || rep.Failed() {
		t.Fatalf("known failure of an unverified model must not block: %+v", rep.Models[0])
	}
	if rep.Models[0].ClaimsSHA256 != ClaimsSHA256(m) {
		t.Fatal("report must carry the claims hash")
	}
}

func TestPublicModeStripsDetailsAndFullRunFlagsUnregistered(t *testing.T) {
	m := probeTestModel(true, false)
	f := &fakeGateway{promptTokens: 400, visionAnswer: "red"}
	srv := httptest.NewServer(f.handler(t, m))
	defer srv.Close()
	base, _ := validateAPIBase(srv.URL + "/v1")
	rep, err := RunProbes(context.Background(), probeConfig{
		APIBase: base, APIKey: testKey, Timeout: 10 * time.Second, Public: true,
		StrictMetadata: true, FullRun: true, AllModels: []Model{{ID: "acme/other"}},
	}, []Model{m})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Models[0].Checks {
		if c.Detail != "" || c.HTTPStatus != 0 {
			t.Fatalf("public mode leaked detail: %+v", c)
		}
	}
	if len(rep.UnregisteredLive) != 1 || rep.UnregisteredLive[0] != m.ID || !rep.Failed() {
		t.Fatalf("strict full run must flag live models missing from the registry: %v", rep.UnregisteredLive)
	}
}

func TestLowestNonZeroEffortAndNullResponseFormatRejected(t *testing.T) {
	m := probeTestModel(false, false)
	m.Capabilities.SupportedReasoningEfforts = []string{"none", "low", "medium", "high"}
	if got := lowestNonZeroEffort(m); got != "low" {
		t.Fatalf("lowestNonZeroEffort = %q, want low", got)
	}
	m.Capabilities.SupportedReasoningEfforts = []string{"none"}
	if got := lowestNonZeroEffort(m); got != "none" {
		t.Fatalf("lowestNonZeroEffort(none-only) = %q, want none", got)
	}

	// Literal JSON null must fail response_format_json.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "null"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11},
		})
	}))
	defer srv.Close()
	base, _ := validateAPIBase(srv.URL + "/v1")
	p := &prober{cfg: probeConfig{APIBase: base, APIKey: testKey, Timeout: 5 * time.Second, Client: srv.Client()}}
	if res := p.checkResponseFormat(context.Background(), probeTestModel(false, false)); res.Pass {
		t.Fatal("checkResponseFormat must reject JSON literal null")
	}
}

func TestProbeMatchesPublicIDOnLiveModels(t *testing.T) {
	m := probeTestModel(false, false)
	m.PublicID = "widget-1"
	m.Aliases = []string{"widget-1", "acme/widget-legacy"}

	fg := &fakeGateway{promptTokens: 10}
	inner := fg.handler(t, m)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		caps := m.Capabilities
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
			"id": m.PublicID, "available": true, "context_length": m.ContextWindow,
			"max_output_tokens": m.MaxOutputTokens, "created": m.Created,
			"aliases": []string{m.ID, "acme/widget-legacy"},
			"capabilities": map[string]any{
				"vision": caps.Vision, "tools": caps.Tools, "custom_tools": caps.CustomTools, "reasoning": caps.Reasoning,
				"reasoning_field": caps.ReasoningField, "response_format": caps.ResponseFormat,
				"supported_reasoning_efforts": caps.SupportedReasoningEfforts,
			},
		}, map[string]any{
			// Routed media entries are not chat registry models and must
			// not be reported as unregistered.
			"id": "acme/image-model", "available": true, "routed": true, "modality": "image",
			"output_modalities": []string{"image"},
			"capabilities":      map[string]any{"image_generation": true, "sizes": []string{"1024x1024"}, "max_images": 1},
		}, map[string]any{
			"id": "acme/video-model", "available": true, "routed": true, "modality": "video",
			"output_modalities": []string{"video"},
			"capabilities":      map[string]any{"video_generation": true, "seconds": []int{4}, "input_reference": false},
		}}})
	})
	mux.Handle("/v1/chat/completions", inner)

	srv := httptest.NewServer(mux)
	defer srv.Close()
	base, err := validateAPIBase(srv.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := RunProbes(context.Background(), probeConfig{
		APIBase: base, APIKey: testKey, Timeout: 5 * time.Second, Client: srv.Client(),
		StrictMetadata: true, FullRun: true, AllModels: []Model{m},
	}, []Model{m})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed() || len(rep.UnregisteredLive) != 0 {
		t.Fatalf("public_id live /v1/models must pass strict probe parity: %+v", rep)
	}
}

func runTEEProbe(t *testing.T, status int, body string, wantCalls int) modelReport {
	t.Helper()
	m := probeTestModel(false, false)
	m.TrustTier = trustTierTEE
	inner := (&fakeGateway{promptTokens: 10}).handler(t, m)
	calls := 0
	mux := http.NewServeMux()
	mux.Handle("/v1/models", inner)
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base, err := validateAPIBase(srv.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := RunProbes(context.Background(), probeConfig{APIBase: base, APIKey: testKey, Timeout: 5 * time.Second, RetryDelay: time.Millisecond, StrictMetadata: true}, []Model{m})
	if err != nil {
		t.Fatal(err)
	}
	r := rep.Models[0]
	names := []string{}
	for _, c := range r.Checks {
		names = append(names, c.Name)
	}
	if len(names) != 3 || names[0] != "metadata_parity" || names[1] != "created_parity" || names[2] != "tee_ehbp_required" {
		t.Fatalf("TEE model must run only metadata_parity, created_parity and tee_ehbp_required, got %v", names)
	}
	if calls != wantCalls {
		t.Fatalf("TEE model sent %d plain chat requests, want %d", calls, wantCalls)
	}
	return r
}

func TestProbeTEEEHBPRequiredPasses(t *testing.T) {
	r := runTEEProbe(t, http.StatusBadRequest, `{"error":{"code":"ehbp_required","message":"use EHBP","type":"invalid_request_error"}}`, 1)
	if r.Result != resultPass {
		t.Fatalf("400 ehbp_required must pass, got %+v", r)
	}
}

func TestProbeTEEPlainHTTPSSuccessFails(t *testing.T) {
	r := runTEEProbe(t, http.StatusOK, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`, 1)
	if r.Result != resultFail {
		t.Fatalf("200 on a TEE-only model means the EHBP gate is broken and must fail, got %+v", r)
	}
}

func TestProbeTEEWrongErrorCodeFails(t *testing.T) {
	r := runTEEProbe(t, http.StatusBadRequest, `{"error":{"code":"invalid_model","message":"nope","type":"invalid_request_error"}}`, 1)
	if r.Result != resultFail {
		t.Fatalf("400 without ehbp_required must fail, got %+v", r)
	}
}

func TestProbeTEEUnavailableIsNotAFailure(t *testing.T) {
	r := runTEEProbe(t, http.StatusServiceUnavailable, `{"error":{"code":"routed_backend_unavailable","type":"api_error"}}`, 2) // one retry after an availability status
	if r.Result != resultUnavailable {
		t.Fatalf("503 on a TEE model must be unavailable, got %+v", r)
	}
}

func TestProbeCreatedMismatchIsAdvisoryEvenWhenStrict(t *testing.T) {
	m := probeTestModel(false, false)
	served := m
	served.Created = m.Created + 12345
	f := &fakeGateway{promptTokens: 12}
	srv := httptest.NewServer(f.handler(t, served))
	defer srv.Close()
	base, _ := validateAPIBase(srv.URL + "/v1")
	rep, err := RunProbes(context.Background(), probeConfig{APIBase: base, APIKey: testKey, Timeout: 10 * time.Second, StrictMetadata: true}, []Model{m})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed() || rep.Models[0].Result != resultPass {
		t.Fatalf("created mismatch must not fail strict run: %+v", rep.Models[0])
	}
	var metaOK, createdFound bool
	for _, c := range rep.Models[0].Checks {
		switch c.Name {
		case "metadata_parity":
			metaOK = c.Pass
		case "created_parity":
			createdFound = true
			if c.Pass || !c.Advisory || !strings.Contains(c.Detail, fmt.Sprintf("created registry=%d live=%d", m.Created, served.Created)) {
				t.Fatalf("created_parity check unexpected: %+v", c)
			}
		}
	}
	if !metaOK || !createdFound {
		t.Fatalf("expected passing metadata_parity and advisory created_parity, got %+v", rep.Models[0].Checks)
	}
}
