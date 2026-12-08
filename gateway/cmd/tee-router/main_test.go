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
			_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"tee\"}}],\"usage\":{\"prompt_tokens\":14,\"completion_tokens\":2}}\n\n")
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
			"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 7},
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
	if resp.Header.Get(headerUsagePromptTokens) != "11" || resp.Header.Get(headerUsageCompletionTok) != "7" {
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
	if sResp.Trailer.Get(headerUsagePromptTokens) != "14" || sResp.Trailer.Get(headerUsageCompletionTok) != "2" {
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
	if _, _, status, code, _ := prepareUpstreamPayload("/v1/chat/completions", []byte(`{"model":"m","n":8,"messages":[]}`), "m", "up-m", 256, true, true); status != http.StatusBadRequest || code != "invalid_n" {
		t.Fatalf("expected 400 invalid_n for n=8, got status=%d code=%q", status, code)
	}
	out, _, status, _, _ := prepareUpstreamPayload("/v1/chat/completions", []byte(`{"model":"m","best_of":4,"prompt_cache_key":"shared-leak","prompt_cache_retention":"24h","cache_control":{"type":"ephemeral"},"store":true,"cache_prompt":true,"messages":[]}`), "m", "up-m", 256, true, true)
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
	for _, banned := range []string{"prompt_cache_key", "prompt_cache_retention", "cache_control"} {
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
		got, _, st, _, _ := prepareUpstreamPayload(tc.path, []byte(`{"model":"m","cache_prompt":true,"messages":[],"input":"x"}`), "m", "up-m", 256, true, tc.local)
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
