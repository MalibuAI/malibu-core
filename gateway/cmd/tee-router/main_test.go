package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-ehbp"
)

func TestTEERouterEHBPNonStreamingAndStreaming(t *testing.T) {
	var seenModel string
	var seenMaxTokens int64
	var seenIncludeUsage bool
	var seenEHBPHeader string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenEHBPHeader = r.Header.Get(ehbp.EncapsulatedKeyHeader)
		if r.Header.Get("Authorization") != "Bearer upstream-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		seenModel, _ = req["model"].(string)
		if mt, ok := req["max_tokens"].(float64); ok {
			seenMaxTokens = int64(mt)
		}
		if opts, ok := req["stream_options"].(map[string]any); ok {
			seenIncludeUsage, _ = opts["include_usage"].(bool)
		}

		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hello \"}}]}\n\n")
			flusher.Flush()
			_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"tee\"}}],\"usage\":{\"prompt_tokens\":14,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":9}}}\n\n")
			flusher.Flush()
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-upstream",
			"object":  "chat.completion",
			"model":   seenModel,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 7, "prompt_tokens_details": map[string]any{"cached_tokens": 3}},
		})
	}))
	defer upstream.Close()

	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	router, err := newTEERouter(id, config{
		UpstreamBaseURL:             upstream.URL,
		UpstreamAPIKey:              "upstream-secret",
		AllowUnauthenticatedInbound: true,
		RequireEHBP:                 true,
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newTEERouter: %v", err)
	}
	srv := httptest.NewServer(router.handler())
	defer srv.Close()

	// Discovery endpoints.
	keysResp, err := http.Get(srv.URL + "/.well-known/hpke-keys")
	if err != nil {
		t.Fatalf("GET /.well-known/hpke-keys: %v", err)
	}
	keysResp.Body.Close()
	if keysResp.StatusCode != http.StatusOK || keysResp.Header.Get("Content-Type") != ehbp.KeysMediaType {
		t.Fatalf("unexpected keys discovery response: status=%d ct=%q", keysResp.StatusCode, keysResp.Header.Get("Content-Type"))
	}

	jsonKeysResp, err := http.Get(srv.URL + "/v1/ehbp/keys")
	if err != nil {
		t.Fatalf("GET /v1/ehbp/keys: %v", err)
	}
	var keysPayload map[string]any
	_ = json.NewDecoder(jsonKeysResp.Body).Decode(&keysPayload)
	jsonKeysResp.Body.Close()
	if keysPayload["boundary"] != "proxy" || keysPayload["key_id"] == "" {
		t.Fatalf("unexpected JSON keys payload: %#v", keysPayload)
	}

	// Plaintext request must be rejected when requireEHBP=true.
	plainResp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("plaintext POST: %v", err)
	}
	plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when requireEHBP=true, got %d", plainResp.StatusCode)
	}

	tr, err := ehbp.NewTransport(srv.URL)
	if err != nil {
		t.Fatalf("ehbp.NewTransport: %v", err)
	}
	client := &http.Client{Transport: tr}

	// 1) Non-streaming encrypted chat + expected-model rewrite + max_tokens clamp.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","max_tokens":99999,"messages":[{"role":"user","content":"secret prompt"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerExpectedModel, "deepseek-v4.1-flash-uncensored-tee")
	req.Header.Set(headerUpstreamModel, "upstream-enclave-model")
	req.Header.Set(headerMaxOutputTokens, "2048")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("non-stream request: %v", err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("non-stream read: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, bodyBytes)
	}
	if seenEHBPHeader != "" {
		t.Fatalf("upstream received stripped EHBP header: %q", seenEHBPHeader)
	}
	if seenModel != "upstream-enclave-model" || seenMaxTokens != 2048 {
		t.Fatalf("model/cap rewrite failed: model=%q max_tokens=%d", seenModel, seenMaxTokens)
	}
	if resp.Header.Get(headerUsagePromptTokens) != "11" || resp.Header.Get(headerUsageCompletionTok) != "7" || resp.Header.Get(headerUsageCachedPrompt) != "3" {
		t.Fatalf("unexpected non-stream usage headers: %v", resp.Header)
	}

	// 2) Streaming SSE encrypted chat + include_usage injection + numeric usage trailers.
	sReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","stream":true,"messages":[{"role":"user","content":"stream secret"}]}`))
	sReq.Header.Set("Content-Type", "application/json")
	sResp, err := client.Do(sReq)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	var lines []string
	var commentLines int
	scanner := bufio.NewScanner(sResp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, ":") {
			commentLines++
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("SSE scan: %v", err)
	}
	_ = sResp.Body.Close()
	if !seenIncludeUsage {
		t.Fatalf("expected tee-router to inject stream_options.include_usage=true")
	}
	if commentLines == 0 {
		t.Fatalf("expected 256-byte SSE bucket padding comment lines")
	}
	if len(lines) != 3 || lines[2] != "data: [DONE]" {
		t.Fatalf("unexpected SSE lines: %#v", lines)
	}
	if sResp.Trailer.Get(headerUsagePromptTokens) != "14" || sResp.Trailer.Get(headerUsageCompletionTok) != "2" || sResp.Trailer.Get(headerUsageCachedPrompt) != "9" {
		t.Fatalf("unexpected SSE usage trailers: %v", sResp.Trailer)
	}

	// 3) Model mismatch rejects cleanly without hitting upstream.
	mismatchReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"wrong-model","messages":[{"role":"user","content":"x"}]}`))
	mismatchReq.Header.Set(headerExpectedModel, "deepseek-v4.1-flash-uncensored-tee")
	mismatchResp, err := client.Do(mismatchReq)
	if err != nil {
		t.Fatalf("mismatch request: %v", err)
	}
	mismatchResp.Body.Close()
	if mismatchResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on model mismatch, got %d", mismatchResp.StatusCode)
	}

	// 4) Key rotation triggers 422 problem+json -> Transport sees KeyConfigError -> refreshes cleanly.
	rotated, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity rotated: %v", err)
	}
	router.setIdentity(rotated)

	staleReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"hi"}]}`))
	_, err = client.Do(staleReq)
	if err == nil || !ehbp.IsKeyConfigError(err) || !errors.Is(err, &ehbp.Error{Code: ehbp.KeyConfigMismatch}) {
		t.Fatalf("expected 422 KeyConfigError, got %v", err)
	}
	if err := tr.SyncServerPublicKey(); err != nil {
		t.Fatalf("SyncServerPublicKey after rotation: %v", err)
	}
	retryReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"hi"}]}`))
	retryResp, err := client.Do(retryReq)
	if err != nil {
		t.Fatalf("retry after rekey failed: %v", err)
	}
	retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("retry status = %d", retryResp.StatusCode)
	}
}

func TestTEERouterHardening(t *testing.T) {
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	// Missing inbound token without AllowUnauthenticatedInbound fails closed.
	if _, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:8000"}, slog.New(slog.NewJSONHandler(io.Discard, nil))); err == nil {
		t.Fatal("expected error when inbound-auth-token is empty and allow-unauthenticated-inbound is false")
	}
	// Non-loopback plain HTTP upstream fails closed.
	if _, err := newTEERouter(id, config{UpstreamBaseURL: "http://example.invalid:8000", InboundAuthToken: "tok"}, slog.New(slog.NewJSONHandler(io.Discard, nil))); err == nil {
		t.Fatal("expected error on non-loopback http upstream")
	}
	// n != 1 rejected, best_of dropped, omitted max_tokens injected.
	if _, _, status, code, _ := prepareUpstreamPayload("/v1/chat/completions", []byte(`{"model":"m","n":8,"messages":[]}`), "m", "up-m", 256, true, true, ""); status != http.StatusBadRequest || code != "invalid_n" {
		t.Fatalf("expected 400 invalid_n for n=8, got status=%d code=%q", status, code)
	}
	out, _, status, _, _ := prepareUpstreamPayload("/v1/chat/completions", []byte(`{"model":"m","best_of":4,"prompt_cache_key":"shared-leak","prompt_cache_retention":"24h","cache_control":{"type":"ephemeral"},"cache_salt":"buyer-chosen","store":false,"cache_prompt":true,"messages":[]}`), "m", "up-m", 256, true, true, "")
	if status != 0 {
		t.Fatalf("unexpected status=%d", status)
	}
	var parsed map[string]any
	_ = json.Unmarshal(out, &parsed)
	if _, hasBestOf := parsed["best_of"]; hasBestOf {
		t.Fatalf("expected best_of dropped, got %s", string(out))
	}
	if parsed["max_tokens"] != float64(256) {
		t.Fatalf("expected max_tokens=256 injected when omitted, got %v", parsed["max_tokens"])
	}
	for _, banned := range []string{"prompt_cache_key", "prompt_cache_retention", "cache_control", "cache_salt"} {
		if _, present := parsed[banned]; present {
			t.Fatalf("strict-ZDR must strip %s, got %s", banned, string(out))
		}
	}
	if parsed["store"] != false || parsed["cache_prompt"] != false {
		t.Fatalf("strict-ZDR must force store=false and cache_prompt=false, got %s", string(out))
	}
	// Remote https upstreams never receive the llama.cpp-only cache_prompt field,
	// and /v1/messages never receives store; a loopback runtime gets cache_prompt on every path.
	for _, tc := range []struct {
		path  string
		local bool
	}{{"/v1/chat/completions", false}, {"/v1/responses", false}, {"/v1/messages", false}, {"/v1/messages", true}, {"/v1/responses", true}} {
		got, _, st, _, _ := prepareUpstreamPayload(tc.path, []byte(`{"model":"m","cache_prompt":true,"messages":[],"input":"x"}`), "m", "up-m", 256, true, tc.local, "")
		if st != 0 {
			t.Fatalf("%s local=%v status=%d", tc.path, tc.local, st)
		}
		var m map[string]any
		_ = json.Unmarshal(got, &m)
		v, has := m["cache_prompt"]
		if tc.local && v != false {
			t.Fatalf("%s local: want cache_prompt=false, got %s", tc.path, string(got))
		}
		if !tc.local && has {
			t.Fatalf("%s remote: cache_prompt must not be sent, got %s", tc.path, string(got))
		}
		if _, hasStore := m["store"]; tc.path == "/v1/messages" && hasStore {
			t.Fatalf("/v1/messages must not receive store, got %s", string(got))
		}
	}
	// Upstream model ID scrubbed back to public expectedModel.
	scrubbed := scrubResponseModel([]byte(`{"id":"1","model":"internal-up-m","system_fingerprint":"fp1"}`), "public-m")
	if !strings.Contains(string(scrubbed), `"public-m"`) || strings.Contains(string(scrubbed), "internal-up-m") || strings.Contains(string(scrubbed), "system_fingerprint") {
		t.Fatalf("model scrubbing failed: %s", string(scrubbed))
	}
}

type stubTDXQuoteProvider struct {
	lastReportData [ehbp.ReportDataSize]byte
	quoteHex       string
	eventLog       string
}

func (s *stubTDXQuoteProvider) Quote(_ context.Context, reportData [ehbp.ReportDataSize]byte) (*ehbp.TDXQuoteResponse, error) {
	s.lastReportData = reportData
	quoteHex := s.quoteHex
	if quoteHex == "" {
		quoteHex = fakeTDXv4Quote(reportData)
	}
	return &ehbp.TDXQuoteResponse{
		QuoteHex: quoteHex,
		EventLog: s.eventLog,
	}, nil
}

// fakeTDXv4Quote builds a structurally valid v4 quote prefix carrying reportData.
func fakeTDXv4Quote(reportData [ehbp.ReportDataSize]byte) string {
	raw := make([]byte, 48+584)
	raw[0] = 4
	copy(raw[48+520:], reportData[:])
	return hex.EncodeToString(raw)
}

func TestTEERouterConfinedZDRTier1(t *testing.T) {
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	// Enclave/TEE boundary must reject disk-persisted --key-file (RAM-only keygen enforced).
	for _, boundary := range []string{"enclave", "tee"} {
		if _, err := newTEERouter(id, config{
			UpstreamBaseURL:  "http://127.0.0.1:8000",
			InboundAuthToken: "tok",
			Boundary:         boundary,
			KeyFile:          "/tmp/must-not-persist.json",
		}, logger); err == nil {
			t.Fatalf("expected error for boundary=%s with KeyFile set", boundary)
		}
	}

	confinementHex := strings.Repeat("ab", 32)
	// A hardware boundary without any quote source is refused (SPEC-054 §1).
	if _, err := newTEERouter(id, config{
		UpstreamBaseURL:  "http://127.0.0.1:8000",
		InboundAuthToken: "tok",
		Boundary:         "tee",
	}, logger); err == nil {
		t.Fatal("expected error for boundary=tee without a quote source")
	}

	stub := &stubTDXQuoteProvider{
		eventLog: `[{"imr":3,"event":"zdr-confined"}]`,
	}
	router, err := newTEERouter(id, config{
		UpstreamBaseURL:        "http://127.0.0.1:8000",
		InboundAuthToken:       "tok",
		Boundary:               "enclave",
		StrictZDR:              true,
		ConfinementProfileHash: confinementHex,
		QuoteProvider:          stub,
	}, logger)
	if err != nil {
		t.Fatalf("newTEERouter: %v", err)
	}
	srv := httptest.NewServer(router.handler())
	defer srv.Close()

	// Fetch /.well-known/hpke-keys and verify X-Malibu-EHBP-Keys-SHA256 matches config bytes.
	keysResp, err := http.Get(srv.URL + "/.well-known/hpke-keys")
	if err != nil {
		t.Fatalf("GET /.well-known/hpke-keys: %v", err)
	}
	ohttpKeys, _ := io.ReadAll(keysResp.Body)
	keysResp.Body.Close()
	if keysResp.StatusCode != http.StatusOK {
		t.Fatalf("keys status=%d", keysResp.StatusCode)
	}
	hdrSum := keysResp.Header.Get(ehbp.HeaderKeysSHA256)
	wantSum := ehbp.ConfigSHA256(ohttpKeys)
	if hdrSum != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("X-Malibu-EHBP-Keys-SHA256=%q want %q", hdrSum, hex.EncodeToString(wantSum[:]))
	}

	// Fetch /v1/ehbp/attestation and verify report_data binds SHA256(ohttp-keys) + confinement hash.
	attResp, err := http.Get(srv.URL + "/v1/ehbp/attestation")
	if err != nil {
		t.Fatalf("GET /v1/ehbp/attestation: %v", err)
	}
	defer attResp.Body.Close()
	if attResp.StatusCode != http.StatusOK {
		t.Fatalf("attestation status=%d", attResp.StatusCode)
	}
	if attResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("attestation Cache-Control=%q want no-store", attResp.Header.Get("Cache-Control"))
	}
	var bundle ehbp.TDXAttestationBundle
	if err := json.NewDecoder(attResp.Body).Decode(&bundle); err != nil {
		t.Fatalf("decode attestation bundle: %v", err)
	}
	if !bundle.Attested || !bundle.RAMOnlyKey || bundle.Boundary != "enclave" {
		t.Fatalf("unexpected bundle flags: %+v", bundle)
	}
	if bundle.QuoteHex != fakeTDXv4Quote(stub.lastReportData) || bundle.ConfinementHash != confinementHex {
		t.Fatalf("unexpected quote/confinement: %+v", bundle)
	}
	rdBytes, err := hex.DecodeString(bundle.ReportDataHex)
	if err != nil || len(rdBytes) != ehbp.ReportDataSize {
		t.Fatalf("invalid report_data_hex: %q err=%v", bundle.ReportDataHex, err)
	}
	var rd [ehbp.ReportDataSize]byte
	copy(rd[:], rdBytes)
	if err := ehbp.VerifyReportDataBinding(ohttpKeys, rd); err != nil {
		t.Fatalf("VerifyReportDataBinding failed: %v", err)
	}
	if rd != stub.lastReportData {
		t.Fatalf("quote provider received different report_data than returned in bundle")
	}
}

func TestPrepareUpstreamPayloadRefusesStatefulRequests(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","input":"x","previous_response_id":"resp_1"}`,
		`{"model":"m","input":"x","store":true}`,
		`{"model":"m","input":"x","conversation":"conv_1"}`,
		`{"model":"m","input":"x","conversation":{"id":"conv_1"}}`,
		`{"model":"m","input":"x","background":true}`,
		`{"model":"m","input":"x","container":"ctr_1"}`,
		`{"model":"m","input":"x","mcp_servers":[{"url":"https://mcp.example"}]}`,
	} {
		_, _, status, code, _ := prepareUpstreamPayload("/v1/responses", []byte(body), "m", "", 0, true, false, "")
		if status != http.StatusBadRequest || code != "zdr_stateful_unsupported" {
			t.Fatalf("%s: status=%d code=%q", body, status, code)
		}
	}
	for _, body := range []string{
		`{"model":"m","input":"x","previous_response_id":null,"store":false}`,
		`{"model":"m","input":"x","previous_response_id":""}`,
		`{"model":"m","input":"x","conversation":null,"background":false}`,
	} {
		if _, _, status, code, _ := prepareUpstreamPayload("/v1/responses", []byte(body), "m", "", 0, true, false, ""); status != 0 {
			t.Fatalf("%s: status=%d code=%q", body, status, code)
		}
	}
	// Outside strict ZDR the fields pass through untouched.
	out, _, status, _, _ := prepareUpstreamPayload("/v1/responses", []byte(`{"model":"m","input":"x","store":true}`), "m", "", 0, false, false, "")
	if status != 0 || !strings.Contains(string(out), `"store":true`) {
		t.Fatalf("non-strict: status=%d body=%s", status, out)
	}
}

func TestPrepareUpstreamPayloadCacheSalt(t *testing.T) {
	body := []byte(`{"model":"m","cache_salt":"buyer","prompt_cache_key":"k","messages":[{"role":"user","content":[{"type":"text","text":"x","cache_salt":"nested"}]}]}`)
	out, _, status, _, _ := prepareUpstreamPayload("/v1/chat/completions", body, "m", "", 0, true, true, "enclave-salt")
	if status != 0 {
		t.Fatalf("status=%d", status)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	if m["cache_salt"] != "enclave-salt" || strings.Contains(string(out), "buyer") || strings.Contains(string(out), "nested") || m["prompt_cache_key"] != nil {
		t.Fatalf("salted payload = %s", out)
	}
	// A remote upstream never receives a salt even if one is supplied.
	out, _, _, _, _ = prepareUpstreamPayload("/v1/chat/completions", body, "m", "", 0, true, false, "enclave-salt")
	if strings.Contains(string(out), "cache_salt") {
		t.Fatalf("remote payload carries cache_salt: %s", out)
	}
}

func TestEnclaveCacheSalt(t *testing.T) {
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	if _, err := newTEERouter(id, config{UpstreamBaseURL: "https://upstream.invalid", InboundAuthToken: "tok", EnclaveCache: "vllm-salt"}, logger); err == nil {
		t.Fatal("vllm-salt accepted with a remote upstream")
	}
	if _, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:8000", InboundAuthToken: "tok", EnclaveCache: "on"}, logger); err == nil {
		t.Fatal("unknown enclave-cache mode accepted")
	}
	if _, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:8000", InboundAuthToken: "tok", EnclaveCache: "vllm-salt"}, logger); err == nil {
		t.Fatal("vllm-salt accepted without --strict-zdr and --require-ehbp")
	}
	if _, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:8000", InboundAuthToken: "tok", EnclaveCache: "vllm-salt", StrictZDR: true}, logger); err == nil {
		t.Fatal("vllm-salt accepted without --require-ehbp")
	}
	tr, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:8000", InboundAuthToken: "tok", EnclaveCache: "vllm-salt", StrictZDR: true, RequireEHBP: true}, logger)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:8000", InboundAuthToken: "tok", EnclaveCache: "vllm-salt", StrictZDR: true, RequireEHBP: true}, logger)
	if err != nil {
		t.Fatal(err)
	}
	req := func(scope ...string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for _, s := range scope {
			r.Header.Add(headerCacheScope, s)
		}
		return r
	}
	salt := func(tr *teeRouter, r *http.Request, fp, model string, loopback bool) string {
		t.Helper()
		s, err := tr.enclaveCacheSalt(r, fp, model, loopback)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a := salt(tr, req("acct_a"), "fp1", "m", true)
	if a == "" || a != salt(tr, req("acct_a"), "fp1", "M", true) {
		t.Fatal("same scope, key and model must share a salt")
	}
	for name, got := range map[string]string{
		"other scope":     salt(tr, req("acct_b"), "fp1", "m", true),
		"other model":     salt(tr, req("acct_a"), "fp1", "m2", true),
		"rotated key":     salt(tr, req("acct_a"), "fp2", "m", true),
		"other boot":      salt(other, req("acct_a"), "fp1", "m", true),
		"no scope":        salt(tr, req(), "fp1", "m", true),
		"invalid scope":   salt(tr, req("acct a"), "fp1", "m", true),
		"duplicate scope": salt(tr, req("acct_a", "acct_a"), "fp1", "m", true),
	} {
		if got == "" || got == a {
			t.Fatalf("%s: salt %q must differ from %q", name, got, a)
		}
	}
	if salt(tr, req(), "fp1", "m", true) == salt(tr, req(), "fp1", "m", true) {
		t.Fatal("unscoped requests must not share a salt")
	}
	if salt(tr, req("acct_a"), "fp1", "m", false) != "" {
		t.Fatal("remote upstream got a salt")
	}
	off, _ := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:8000", InboundAuthToken: "tok"}, logger)
	if salt(off, req("acct_a"), "fp1", "m", true) != "" {
		t.Fatal("mode off produced a salt")
	}
}

func TestExtractUsageCachedPromptTokens(t *testing.T) {
	for _, tc := range []struct {
		raw                       string
		prompt, completion, cache int64
	}{
		{`{"usage":{"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":60}}}`, 100, 5, 60},
		{`{"response":{"usage":{"input_tokens":80,"output_tokens":4,"input_tokens_details":{"cached_tokens":50}}}}`, 80, 4, 50},
		{`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":70,"cache_creation_input_tokens":20,"output_tokens":1}}}`, 100, 1, 70},
		{`{"usage":{"prompt_tokens":10,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":99}}}`, 10, 1, 0},
	} {
		u := extractUsageFromJSON([]byte(tc.raw))
		if !u.SawUsage || u.Prompt != tc.prompt || u.Completion != tc.completion || u.CachedPrompt != tc.cache {
			t.Fatalf("%s: got %+v", tc.raw, u)
		}
	}
}

func TestEnclaveCacheServesOnlyChatCompletions(t *testing.T) {
	var hits atomic.Int64
	var seenSalt atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if s, ok := body["cache_salt"].(string); ok {
			seenSalt.Store(s)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 1},
		})
	}))
	defer upstream.Close()
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	router, err := newTEERouter(id, config{
		UpstreamBaseURL: upstream.URL, AllowUnauthenticatedInbound: true,
		RequireEHBP: true, StrictZDR: true, EnclaveCache: "vllm-salt",
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newTEERouter: %v", err)
	}
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	tr, err := ehbp.NewTransport(srv.URL)
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	client := &http.Client{Transport: tr}
	post := func(path, body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerCacheScope, "cs_abc")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp
	}
	if resp := post("/v1/responses", `{"model":"m","input":"x"}`); resp.StatusCode != http.StatusBadRequest || hits.Load() != 0 {
		t.Fatalf("responses under enclave cache: status=%d upstream hits=%d", resp.StatusCode, hits.Load())
	}
	if resp := post("/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"x"}]}`); resp.StatusCode != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("chat under enclave cache: status=%d upstream hits=%d", resp.StatusCode, hits.Load())
	}
	if s, _ := seenSalt.Load().(string); s == "" {
		t.Fatal("chat request reached the engine without an enclave cache_salt")
	}
}

func TestPrepareUpstreamPayloadRefusesHostedTools(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","input":"x","tools":[{"type":"mcp","server_url":"https://mcp.example"}]}`,
		`{"model":"m","input":"x","tools":[{"type":"code_interpreter","container":{"type":"auto"}}]}`,
		`{"model":"m","input":"x","tools":[{"type":"file_search","vector_store_ids":["vs_1"]}]}`,
		`{"model":"m","input":"x","tools":[{"type":"web_search_preview"}]}`,
		`{"model":"m","input":"x","tools":[{"type":"web_search"}]}`,
		`{"model":"m","input":"x","tools":[{"type":"image_generation"}]}`,
		`{"model":"m","messages":[],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
		`{"model":"m","input":"x","prompt":{"id":"pmpt_1"}}`,
		`{"model":"m","messages":[],"web_search_options":{}}`,
		`{"model":"m","messages":[],"tools":"bad"}`,
	} {
		if _, _, status, code, _ := prepareUpstreamPayload("/v1/responses", []byte(body), "m", "", 0, true, false, ""); status != http.StatusBadRequest || code != "zdr_stateful_unsupported" {
			t.Fatalf("%s: status=%d code=%q", body, status, code)
		}
	}
	for _, body := range []string{
		`{"model":"m","messages":[],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"container":{"type":"string"}}}}}]}`,
		`{"model":"m","messages":[],"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`,
		`{"model":"m","messages":[],"tools":[{"type":"bash_20250124","name":"bash"},{"type":"custom","name":"c"}]}`,
		`{"model":"m","input":"x","tools":[{"type":"shell"},{"type":"apply_patch"}]}`,
		`{"model":"m","messages":[],"tools":[{"type":"memory_20250818","name":"memory"}]}`,
		`{"model":"m","messages":[],"tools":[]}`,
	} {
		if _, _, status, code, _ := prepareUpstreamPayload("/v1/chat/completions", []byte(body), "m", "", 0, true, false, ""); status != 0 {
			t.Fatalf("%s: status=%d code=%q", body, status, code)
		}
	}
}

func TestFirstHostedToolClientAllowlist(t *testing.T) {
	allowed := []string{
		`[{"type":"shell"}]`,
		`[{"type":"shell","environment":{"type":"local"}}]`,
		`[{"type":"apply_patch"}]`,
		`[{"type":"memory_20250818","name":"memory"}]`,
		`[{"type":"memory_20260101","name":"memory"}]`,
		`[{"type":"local_shell"},{"type":"computer_use_preview"},{"type":"function"}]`,
	}
	for _, raw := range allowed {
		if typ, bad := firstHostedTool(json.RawMessage(raw)); bad {
			t.Fatalf("firstHostedTool(%s) = (%q, true), want allowed", raw, typ)
		}
	}
	refused := []struct {
		raw  string
		want string
	}{
		{`[{"type":"web_search"}]`, "web_search"},
		{`[{"type":"web_search_preview"}]`, "web_search_preview"},
		{`[{"type":"file_search"}]`, "file_search"},
		{`[{"type":"code_interpreter"}]`, "code_interpreter"},
		{`[{"type":"mcp"}]`, "mcp"},
		{`[{"type":"image_generation"}]`, "image_generation"},
		{`[{"type":"memory"}]`, "memory"},
		{`[{"type":"shell","environment":{"type":"container_auto"}}]`, "shell"},
		{`[{"type":"shell","environment":{"type":"local","skills":["x"]}}]`, "shell"},
		{`[{"type":"shell","container":{"type":"auto"}}]`, "shell"},
		{`[{"type":"shell","container_reference":"c_1"}]`, "shell"},
		{`[{"type":"apply_patch","environment":{"type":"local"}}]`, "apply_patch"},
		{`[{"type":"apply_patch","container":{"type":"auto"}}]`, "apply_patch"},
	}
	for _, tc := range refused {
		if typ, bad := firstHostedTool(json.RawMessage(tc.raw)); !bad || typ != tc.want {
			t.Fatalf("firstHostedTool(%s) = (%q, %v), want (%q, true)", tc.raw, typ, bad, tc.want)
		}
	}
}

func TestTEEStreamLineReader(t *testing.T) {
	// Boundary-split CRLF across the 16 KiB initial buffer, bare CR, LF, and long line.
	longPrefix := strings.Repeat("a", teeStreamReaderInitialBytes-1)
	input := longPrefix + "\r\nsecond\rthird\n" + strings.Repeat("b", teeStreamReaderInitialBytes+500) + "\nfinal"
	r := newTEEStreamLineReader(strings.NewReader(input), maxSSELineBytes)
	defer r.Clear()

	want := []string{
		longPrefix,
		"second",
		"third",
		strings.Repeat("b", teeStreamReaderInitialBytes+500),
		"final",
	}
	var got []string
	for {
		line, ok, err := r.ReadLine()
		if err != nil {
			t.Fatalf("ReadLine err: %v", err)
		}
		if !ok {
			break
		}
		got = append(got, line)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d len=%d want len=%d", i, len(got[i]), len(want[i]))
		}
	}

	// Oversized line returns bufio.ErrTooLong, clears buffers immediately, and stays sticky.
	over := newTEEStreamLineReader(strings.NewReader(strings.Repeat("x", 128)+"\n"), 64)
	if _, _, err := over.ReadLine(); !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("oversize err = %v, want ErrTooLong", err)
	}
	for i, b := range over.buf {
		if b != 0 {
			t.Fatalf("overflow did not clear buf at %d", i)
		}
	}
	if _, _, err := over.ReadLine(); !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("sticky oversize err = %v, want ErrTooLong", err)
	}
	// appendAcc caps capacity at maxLine and zeroes replaced backing arrays.
	accTest := newTEEStreamLineReader(strings.NewReader(""), 40000)
	accTest.appendAcc([]byte(strings.Repeat("p", 17000)))
	oldSlice := accTest.acc[:cap(accTest.acc)]
	accTest.appendAcc([]byte(strings.Repeat("q", 3000)))
	for i, b := range oldSlice {
		if b != 0 {
			t.Fatalf("appendAcc left non-zero byte in replaced backing array at %d", i)
		}
	}
	oldSlice2 := accTest.acc[:cap(accTest.acc)]
	accTest.appendAcc([]byte(strings.Repeat("r", 20000)))
	if cap(accTest.acc) > 40000 {
		t.Fatalf("appendAcc cap=%d exceeded maxLine=40000", cap(accTest.acc))
	}
	for i, b := range oldSlice2 {
		if b != 0 {
			t.Fatalf("appendAcc left non-zero byte in second replaced backing array at %d", i)
		}
	}
	// Reader returning (0, nil) forever yields io.ErrNoProgress.
	stuck := newTEEStreamLineReader(zeroReader{}, 64)
	if _, _, err := stuck.ReadLine(); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("stuck reader err=%v want io.ErrNoProgress", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read([]byte) (int, error) { return 0, nil }

func TestTEERouterRequireStreamHeader(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	tr, err := newTEERouter(id, config{
		UpstreamBaseURL:             upstream.URL,
		AllowUnauthenticatedInbound: true,
		RequireEHBP:                 true,
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newTEERouter: %v", err)
	}
	srv := httptest.NewServer(tr.handler())
	defer srv.Close()

	transport, err := ehbp.NewTransport(srv.URL)
	if err != nil {
		t.Fatalf("ehbp.NewTransport: %v", err)
	}
	client := &http.Client{Transport: transport}

	// Non-streaming body with X-Malibu-EHBP-Require-Stream: 1 must fail before upstream.
	reqNonStream, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	reqNonStream.Header.Set("Content-Type", "application/json")
	reqNonStream.Header.Set(headerRequireStream, "1")
	respNonStream, err := client.Do(reqNonStream)
	if err != nil {
		t.Fatalf("non-stream request: %v", err)
	}
	bodyNonStream, _ := io.ReadAll(respNonStream.Body)
	_ = respNonStream.Body.Close()
	if respNonStream.StatusCode != http.StatusBadRequest || !strings.Contains(string(bodyNonStream), "ehbp_stream_required") {
		t.Fatalf("want 400 ehbp_stream_required, got status=%d body=%s", respNonStream.StatusCode, bodyNonStream)
	}
	if respNonStream.Header.Get(headerStreamEnforced) != "1" {
		t.Fatalf("expected %s=1 on rejected non-stream response, got %q", headerStreamEnforced, respNonStream.Header.Get(headerStreamEnforced))
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("non-stream request reached upstream %d times", upstreamHits.Load())
	}

	// Streaming body with X-Malibu-EHBP-Require-Stream: 1 must succeed and echo the header.
	reqStream, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqStream.Header.Set("Content-Type", "application/json")
	reqStream.Header.Set(headerRequireStream, "1")
	respStream, err := client.Do(reqStream)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	_, _ = io.ReadAll(respStream.Body)
	_ = respStream.Body.Close()
	if respStream.StatusCode != http.StatusOK {
		t.Fatalf("want 200 on stream request, got %d", respStream.StatusCode)
	}
	if respStream.Header.Get(headerStreamEnforced) != "1" {
		t.Fatalf("expected %s=1 on streaming response, got %q", headerStreamEnforced, respStream.Header.Get(headerStreamEnforced))
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("want 1 upstream hit, got %d", upstreamHits.Load())
	}
}
