package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

func TestGatedRequestRefusal(t *testing.T) {
	const path = "/v1/chat/completions"
	refused := []string{
		`{"model":"m","n":2}`,
		`{"model":"m","n":0}`,
		`{"model":"m","n":"1"}`,
		`{"model":"m","logprobs":true}`,
		`{"model":"m","logprobs":1}`,
		`{"model":"m","top_logprobs":0}`,
		`{"model":"m","tools":[]}`,
		`{"model":"m","tools":[{"type":"function","function":{"name":"f"}}]}`,
		`{"model":"m","tool_choice":"auto"}`,
		`{"model":"m","functions":[{"name":"f"}]}`,
		`{"model":"m","function_call":"auto"}`,
		`{"model":"m","tools":null,"tools":[{"type":"function"}]}`,
		// Case variants and fields off the allowlist.
		`{"model":"m","Tools":[{"type":"function"}]}`,
		`{"model":"m","N":2}`,
		`{"model":"m","LogProbs":true}`,
		`{"model":"m","Top_Logprobs":5}`,
		`{"model":"m","prompt_logprobs":1}`,
		`{"model":"m","echo":true}`,
		`{"model":"m","modalities":["audio"]}`,
		`{"model":"m","tools":null}`,
		// Messages: text only, from the four roles.
		`{"model":"m","messages":[{"role":"tool","content":"x","tool_call_id":"a"}]}`,
		`{"model":"m","messages":[{"role":"assistant","content":"x","tool_calls":[]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		`{"model":"m","messages":[{"role":"user"}]}`,
		`{"model":"m","messages":{"role":"user","content":"x"}}`,
		// Gated requests must stream (R038).
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":null}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":"true"}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":1}`,
		`{"model":"m","messages":[{"role":"user","content":"hi","name":"n"}],"stream":true}`,
		// no free text outside the messages
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stop":["x"]}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"reasoning_effort":"high. more text"}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"reasoning_effort":1}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"temperature":"0.2 text"}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"seed":"1"}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":"text"}}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"x":true}}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":"text"}`,
		`{"model":["text"],"messages":[{"role":"user","content":"hi"}],"stream":true}`,
	}
	for _, body := range refused {
		if status, code, _ := gatedRequestRefusal(path, true, []byte(body)); status != http.StatusBadRequest || code != gatedkey.CodeParameterUnsupported {
			t.Errorf("%s: status %d code %q; want 400 %s", body, status, code, gatedkey.CodeParameterUnsupported)
		}
	}
	allowed := []string{
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`,
		`{"model":"m","n":1,"logprobs":false,"stream":true}`,
		`{"model":"m","n":null,"logprobs":null,"stream":true}`,
		`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"u"},{"role":"assistant","content":""}],"stream":true,"max_tokens":16384,"reasoning_effort":"low"}`,
		`{"model":"m","stream":true,"reasoning_effort":"medium","temperature":null}`,
		`{"model":"m","stream":true,"reasoning_effort":"high","stream_options":{"include_usage":false}}`,
		`{"model":"m","stream":true,"stream_options":{"include_usage":true},"max_completion_tokens":5,"temperature":0.2,"top_p":1,"seed":1,"frequency_penalty":0,"presence_penalty":0}`,
	}
	for _, body := range allowed {
		if status, _, _ := gatedRequestRefusal(path, true, []byte(body)); status != 0 {
			t.Errorf("%s: refused with %d", body, status)
		}
	}
	for _, body := range []string{`not json`, `null`, `[]`, `"x"`} {
		if status, code, _ := gatedRequestRefusal(path, true, []byte(body)); status != http.StatusBadRequest || code != "invalid_json" {
			t.Errorf("%s: status %d code %q; want 400 invalid_json", body, status, code)
		}
	}
	if status, _, _ := gatedRequestRefusal(path, false, []byte(`{"model":"m"}`)); status == 0 {
		t.Error("plaintext gated request allowed")
	}
	if status, _, _ := gatedRequestRefusal("/v1/responses", true, []byte(`{"model":"m"}`)); status == 0 {
		t.Error("gated request on another path allowed")
	}
}

func TestGatedHopHeaderRefusesEndToEnd(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	router, err := newTEERouter(id, config{
		UpstreamBaseURL: upstream.URL, UpstreamAPIKey: "k", AllowUnauthenticatedInbound: true, RequireEHBP: true,
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	tr, err := ehbp.NewTransport(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: tr}
	var lastApplied string
	send := func(body string, gated bool) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if gated {
			req.Header.Set(gatedkey.HopHeader, "1")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		lastApplied = resp.Header.Get(gatedkey.AppliedHeader)
		return resp.StatusCode
	}
	if code := send(`{"model":"m","messages":[{"role":"user","content":"hi"}],"logprobs":true}`, true); code != http.StatusBadRequest {
		t.Fatalf("gated logprobs = %d", code)
	}
	if lastApplied != gatedkey.AppliedValue {
		t.Fatal("gated refusal lacked the applied header")
	}
	if upstreamCalls.Load() != 0 {
		t.Fatal("refused gated request reached upstream")
	}
	// No classifier in this compose: the gate fails closed before upstream.
	if code := send(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`, true); code != http.StatusServiceUnavailable {
		t.Fatalf("gated chat without a classifier = %d; want 503", code)
	}
	if lastApplied != gatedkey.AppliedValue {
		t.Fatal("gated response lacked the applied header")
	}
	if upstreamCalls.Load() != 0 {
		t.Fatal("gated request without a classifier reached upstream")
	}
	if code := send(`{"model":"m","messages":[{"role":"user","content":"hi"}],"logprobs":true}`, false); code != http.StatusOK {
		t.Fatalf("ungated logprobs = %d", code)
	}
	if lastApplied != "" {
		t.Fatal("ungated response carried the applied header")
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d; want 1", upstreamCalls.Load())
	}
}
