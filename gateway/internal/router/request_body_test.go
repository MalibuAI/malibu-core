package router

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
)

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

type fakeTimeoutNetError struct{ timeout bool }

func (e fakeTimeoutNetError) Error() string   { return "fake net error" }
func (e fakeTimeoutNetError) Timeout() bool   { return e.timeout }
func (e fakeTimeoutNetError) Temporary() bool { return e.timeout }

func TestParseContentEncoding(t *testing.T) {
	accepted := []struct {
		values []string
		want   string
	}{
		{nil, "identity"},
		{[]string{"identity"}, "identity"},
		{[]string{"\tIDENTITY "}, "identity"},
		{[]string{"gzip"}, "gzip"},
		{[]string{" GZIP\t"}, "gzip"},
		{[]string{"GzIp"}, "gzip"},
	}
	for _, tc := range accepted {
		got, ok := parseContentEncoding(tc.values)
		if !ok || got != tc.want {
			t.Fatalf("parseContentEncoding(%#v) = (%q, %v), want (%q, true)", tc.values, got, ok, tc.want)
		}
	}

	rejected := [][]string{
		{""},
		{"   "},
		{"br"},
		{"deflate"},
		{"zstd"},
		{"x-gzip"},
		{"gzip, gzip"},
		{"identity, gzip"},
		{"gzip, identity"},
		{"gzip,"},
		{",gzip"},
		{"gzip;q=1"},
		{"gzip", "gzip"},
		{"identity", "gzip"},
		{"\u00a0gzip"},
		{"gzip\n"},
		{"gzip\r"},
		{"\u212azip"},
	}
	for _, vals := range rejected {
		if got, ok := parseContentEncoding(vals); ok {
			t.Fatalf("parseContentEncoding(%#v) = (%q, true), want rejected", vals, got)
		}
	}
}

func TestDecodeGzipRequestBody(t *testing.T) {
	payload := []byte(`{"model":"model-a","messages":[{"role":"user","content":"hello"}]}`)
	compressed := gzipBytes(t, payload)

	got, err := decodeGzipRequestBody(compressed, 1024)
	if err != nil {
		t.Fatalf("valid gzip: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("decoded=%q want=%q", got, payload)
	}

	// Exact output cap boundary succeeds.
	exact, err := decodeGzipRequestBody(compressed, int64(len(payload)))
	if err != nil || !bytes.Equal(exact, payload) {
		t.Fatalf("exact cap: err=%v len=%d want=%d", err, len(exact), len(payload))
	}

	// One byte over the output cap returns errRequestBodyTooLarge.
	if _, err := decodeGzipRequestBody(compressed, int64(len(payload)-1)); !errors.Is(err, errRequestBodyTooLarge) {
		t.Fatalf("over-by-1: err=%v want errRequestBodyTooLarge", err)
	}

	// Zip-bomb (small compressed payload expanding well past cap).
	bomb := gzipBytes(t, bytes.Repeat([]byte("a"), 512<<10))
	if int64(len(bomb)) >= 16<<10 {
		t.Fatalf("expected compact bomb fixture, got %d bytes", len(bomb))
	}
	if _, err := decodeGzipRequestBody(bomb, 64<<10); !errors.Is(err, errRequestBodyTooLarge) {
		t.Fatalf("zip bomb: err=%v want errRequestBodyTooLarge", err)
	}

	// Corrupt/empty/truncated/bad-CRC/multi-member/trailing-bytes all fail as invalid gzip.
	badCRC := append([]byte(nil), compressed...)
	badCRC[len(badCRC)-5] ^= 0xff
	multiMember := append(append([]byte(nil), compressed...), compressed...)
	trailing := append(append([]byte(nil), compressed...), 'x')

	badCases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"not gzip", []byte(`{"model":"model-a"}`)},
		{"truncated", compressed[:len(compressed)-3]},
		{"bad crc", badCRC},
		{"multi member", multiMember},
		{"trailing garbage", trailing},
	}
	for _, tc := range badCases {
		if _, err := decodeGzipRequestBody(tc.data, 1024); !errors.Is(err, errInvalidGzipRequestBody) {
			t.Fatalf("%s: err=%v want errInvalidGzipRequestBody", tc.name, err)
		}
	}
}

func TestIsRequestBodyTimeoutAndWriteError(t *testing.T) {
	timeoutErrs := []error{
		os.ErrDeadlineExceeded,
		fmt.Errorf("read tcp: %w", os.ErrDeadlineExceeded),
		fakeTimeoutNetError{timeout: true},
		context.DeadlineExceeded,
	}
	for _, err := range timeoutErrs {
		if !isRequestBodyTimeout(err) {
			t.Fatalf("isRequestBodyTimeout(%v) = false, want true", err)
		}
		rr := httptest.NewRecorder()
		writeRequestBodyReadError(rr, err)
		if rr.Code != http.StatusRequestTimeout {
			t.Fatalf("err=%v status=%d want 408", err, rr.Code)
		}
		if rr.Header().Get("Connection") != "close" {
			t.Fatalf("err=%v Connection=%q want close", err, rr.Header().Get("Connection"))
		}
		if rr.Header().Get("Retry-After") != "1" {
			t.Fatalf("err=%v Retry-After=%q want 1", err, rr.Header().Get("Retry-After"))
		}
		if rr.Header().Get("X-Should-Retry") != "true" {
			t.Fatalf("err=%v X-Should-Retry=%q want true", err, rr.Header().Get("X-Should-Retry"))
		}
		assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "request_body_timeout", true)

		ar := httptest.NewRecorder()
		writeAnthropicRequestBodyReadError(ar, err)
		if ar.Code != http.StatusRequestTimeout || ar.Header().Get("Connection") != "close" ||
			ar.Header().Get("Retry-After") != "1" || ar.Header().Get("X-Should-Retry") != "true" {
			t.Fatalf("anthropic err=%v status=%d headers=%v", err, ar.Code, ar.Header())
		}
		assertAnthropicErrorEnvelope(t, ar.Body.Bytes(), "request_body_timeout", true)

		wr := httptest.NewRecorder()
		writeRequestBodyReadErrorWith(wr, writeError, err, "invalid_request_body", "Could not read request body")
		if wr.Code != http.StatusRequestTimeout || wr.Header().Get("Connection") != "close" ||
			wr.Header().Get("Retry-After") != "1" || wr.Header().Get("X-Should-Retry") != "true" {
			t.Fatalf("writeRequestBodyReadErrorWith err=%v status=%d headers=%v", err, wr.Code, wr.Header())
		}
	}

	nonTimeoutErrs := []error{
		io.ErrUnexpectedEOF,
		fakeTimeoutNetError{timeout: false},
		context.Canceled,
	}
	for _, err := range nonTimeoutErrs {
		if isRequestBodyTimeout(err) {
			t.Fatalf("isRequestBodyTimeout(%v) = true, want false", err)
		}
		rr := httptest.NewRecorder()
		writeRequestBodyReadError(rr, err)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("err=%v status=%d want 400", err, rr.Code)
		}
		if rr.Header().Get("Connection") != "" {
			t.Fatalf("err=%v unexpected Connection=%q", err, rr.Header().Get("Connection"))
		}
		if rr.Header().Get("X-Should-Retry") != "" {
			t.Fatalf("err=%v unexpected X-Should-Retry=%q", err, rr.Header().Get("X-Should-Retry"))
		}
		assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "invalid_request_body", false)
	}
}

func assertOpenAIErrorEnvelope(t *testing.T, body []byte, wantCode string, wantRetryable bool) {
	t.Helper()
	var env struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
			Type      string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error JSON %q: %v", body, err)
	}
	if env.Error.Code != wantCode {
		t.Fatalf("error.code=%q want %q (body=%s)", env.Error.Code, wantCode, body)
	}
	if env.Error.Retryable != wantRetryable {
		t.Fatalf("error.retryable=%v want %v (body=%s)", env.Error.Retryable, wantRetryable, body)
	}
}

func assertAnthropicErrorEnvelope(t *testing.T, body []byte, wantCode string, wantRetryable bool) {
	t.Helper()
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
			Type      string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode anthropic error JSON %q: %v", body, err)
	}
	if env.Type != "error" {
		t.Fatalf("type=%q want error (body=%s)", env.Type, body)
	}
	if env.Error.Code != wantCode {
		t.Fatalf("error.code=%q want %q (body=%s)", env.Error.Code, wantCode, body)
	}
	if env.Error.Retryable != wantRetryable {
		t.Fatalf("error.retryable=%v want %v (body=%s)", env.Error.Retryable, wantRetryable, body)
	}
}

func TestRequestBodyTimeoutReturns408RetryableAcrossEndpoints(t *testing.T) {
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.Features.ResponsesAPIEnabled = true
	}, WithHTTPClient(noopClient()))
	fullKey := createAccountAndKey(t, store, cfg, "acct_body_timeout_408")
	h := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(noopClient()),
		WithInferenceBodyReadTimeouts(150*time.Millisecond, time.Second)).Handler()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       150 * time.Millisecond,
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	endpoints := []struct {
		path      string
		anthropic bool
	}{
		{"/v1/chat/completions", false},
		{"/v1/responses", false},
		{"/v1/messages", true},
		{"/v1/messages/count_tokens", true},
	}
	for _, ep := range endpoints {
		t.Run(ep.path, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

			head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 1024\r\n\r\n{", ep.path, ln.Addr().String(), fullKey)
			if _, err := io.WriteString(conn, head); err != nil {
				t.Fatalf("write partial request: %v", err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("status=%d want 408 body=%s", resp.StatusCode, raw)
			}
			if resp.Header.Get("Retry-After") != "1" {
				t.Fatalf("Retry-After=%q want 1", resp.Header.Get("Retry-After"))
			}
			if resp.Header.Get("X-Should-Retry") != "true" {
				t.Fatalf("X-Should-Retry=%q want true", resp.Header.Get("X-Should-Retry"))
			}
			if !resp.Close {
				t.Fatalf("resp.Close=false want true (Connection: close on 408)")
			}
			if ep.anthropic {
				assertAnthropicErrorEnvelope(t, raw, "request_body_timeout", true)
			} else {
				assertOpenAIErrorEnvelope(t, raw, "request_body_timeout", true)
			}
		})
	}
}

func newPlaintextGzipTestHarness(t *testing.T, bodyLimit int64, opts ...Option) (http.Handler, string, *string, *string) {
	t.Helper()
	var gotBody string
	var gotEncoding string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/poolz") {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
				"pool":[{"model_id":"model-a","state":"ready","slots_free":1,"slots_total":1,"max_context_tokens":4096,"auth_state":"bearer_validated"}]
			}`), nil
		}
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[{"id":"model-a"}]}`), nil
		}
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotEncoding = r.Header.Get("Content-Encoding")
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
			"id":"chatcmpl_gzip","object":"chat.completion","model":"model-a",
			"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7},
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]
		}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.Features.ResponsesAPIEnabled = true
		if bodyLimit > 0 {
			cfg.Limits.RequestBodyBytes = bodyLimit
		}
	}, append([]Option{WithHTTPClient(client)}, opts...)...)
	key := createAccountAndKey(t, store, cfg, "acct_gzip_plaintext")
	return h, key, &gotBody, &gotEncoding
}

func TestGzipRequestBodyAcceptedOnPlaintextEndpoints(t *testing.T) {
	h, key, gotBody, gotEncoding := newPlaintextGzipTestHarness(t, 64<<10)

	cases := []struct {
		path    string
		payload string
		marker  string
		check   func(t *testing.T, code int, body []byte)
	}{
		{
			path:    "/v1/chat/completions",
			payload: `{"model":"model-a","messages":[{"role":"user","content":"gzip-chat-marker"}]}`,
			marker:  "gzip-chat-marker",
		},
		{
			path:    "/v1/messages",
			payload: `{"model":"model-a","max_tokens":16,"messages":[{"role":"user","content":"gzip-msg-marker"}]}`,
			marker:  "gzip-msg-marker",
		},
		{
			path:    "/v1/responses",
			payload: `{"model":"model-a","input":"gzip-resp-marker"}`,
			marker:  "gzip-resp-marker",
		},
		{
			path:    "/v1/messages/count_tokens",
			payload: `{"model":"model-a","messages":[{"role":"user","content":"gzip count tokens"}]}`,
			check: func(t *testing.T, code int, body []byte) {
				var resp struct {
					InputTokens int64 `json:"input_tokens"`
				}
				if err := json.Unmarshal(body, &resp); err != nil || resp.InputTokens <= 0 {
					t.Fatalf("count_tokens code=%d body=%s err=%v", code, body, err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			*gotBody = ""
			*gotEncoding = "sentinel"
			compressed := gzipBytes(t, []byte(tc.payload))
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(compressed))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d want 200 body=%s", rr.Code, rr.Body.String())
			}
			if tc.check != nil {
				tc.check(t, rr.Code, rr.Body.Bytes())
				return
			}
			if !strings.Contains(*gotBody, tc.marker) {
				t.Fatalf("upstream body %q missing marker %q", *gotBody, tc.marker)
			}
			if *gotEncoding != "" {
				t.Fatalf("upstream Content-Encoding=%q want empty", *gotEncoding)
			}
		})
	}
}

func TestGzipRequestBodyErrorsAndCapsAcrossEndpoints(t *testing.T) {
	const limit = int64(64 << 10)
	h, key, _, _ := newPlaintextGzipTestHarness(t, limit)

	bomb := gzipBytes(t, []byte(`{"model":"model-a","messages":[{"role":"user","content":"`+strings.Repeat("z", int(limit)+1024)+`"}]}`))
	if int64(len(bomb)) >= limit {
		t.Fatalf("expected compressed bomb < limit, got %d >= %d", len(bomb), limit)
	}

	endpoints := []struct {
		path      string
		anthropic bool
	}{
		{"/v1/chat/completions", false},
		{"/v1/responses", false},
		{"/v1/messages", true},
		{"/v1/messages/count_tokens", true},
	}

	for _, ep := range endpoints {
		t.Run(ep.path+"/corrupt_gzip", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader([]byte("not-gzip-data")))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", rr.Code, rr.Body.String())
			}
			if ep.anthropic {
				assertAnthropicErrorEnvelope(t, rr.Body.Bytes(), "invalid_request_body", false)
			} else {
				assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "invalid_request_body", false)
			}
		})

		t.Run(ep.path+"/zip_bomb", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader(bomb))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status=%d want 413 body=%s", rr.Code, rr.Body.String())
			}
			if ep.anthropic {
				assertAnthropicErrorEnvelope(t, rr.Body.Bytes(), "request_too_large", false)
			} else {
				assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "request_too_large", false)
			}
		})

		for _, encVals := range [][]string{{"br"}, {"deflate"}, {"gzip, gzip"}, {"identity, gzip"}, {"gzip", "gzip"}} {
			t.Run(ep.path+"/unsupported_"+strings.Join(encVals, "_"), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader([]byte(`{}`)))
				req.Header.Set("Authorization", "Bearer "+key)
				req.Header.Set("Content-Type", "application/json")
				for _, v := range encVals {
					req.Header.Add("Content-Encoding", v)
				}
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				if rr.Code != http.StatusUnsupportedMediaType {
					t.Fatalf("status=%d want 415 body=%s", rr.Code, rr.Body.String())
				}
				if ep.anthropic {
					assertAnthropicErrorEnvelope(t, rr.Body.Bytes(), "request_content_encoding_unsupported", false)
				} else {
					assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "request_content_encoding_unsupported", false)
				}
			})
		}
	}

	// Compressed wire bytes over limit (both declared Content-Length and chunked).
	oversizedWire := bytes.Repeat([]byte{0x1f}, int(limit)+1)
	for _, cl := range []int64{int64(len(oversizedWire)), -1} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(oversizedWire))
		req.ContentLength = cl
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("ContentLength=%d status=%d want 413 body=%s", cl, rr.Code, rr.Body.String())
		}
		assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "request_too_large", false)
	}
}

func TestGzipRejectedForEHBPWalletSessionAndRelayBlind(t *testing.T) {
	t.Run("ehbp", func(t *testing.T) {
		h, key, _, _ := newPlaintextGzipTestHarness(t, 64<<10)
		payload := gzipBytes(t, []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`))
		for _, tc := range []struct {
			path      string
			anthropic bool
		}{
			{"/v1/chat/completions", false},
			{"/v1/messages", true},
		} {
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			req.Header.Set(ehbp.EncapsulatedKeyHeader, "AQID")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("%s status=%d want 415 body=%s", tc.path, rr.Code, rr.Body.String())
			}
			if tc.anthropic {
				assertAnthropicErrorEnvelope(t, rr.Body.Bytes(), "request_content_encoding_unsupported", false)
			} else {
				assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "request_content_encoding_unsupported", false)
			}
		}
	})

	t.Run("wallet_session", func(t *testing.T) {
		h, store, _, cfg := newWalletSessionHarness(t, walletInferenceClient())
		apiKey := createAccountAndKey(t, store, cfg, "acct_wallet_gzip")
		client := registerWalletSessionViaAPI(t, h, cfg, apiKey, "acct_wallet_gzip", []string{"model-a"})

		plain := []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`)
		compressed := gzipBytes(t, plain)

		// Valid signature over compressed wire bytes still rejects gzip with 415.
		req := signedWalletRequest(t, client, http.MethodPost, "/v1/chat/completions", "/v1/chat/completions", "550e8400-e29b-41d4-a716-446655440001", compressed)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("signed gzip status=%d want 415 body=%s", rr.Code, rr.Body.String())
		}
		assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "request_content_encoding_unsupported", false)

		// Signature over plaintext mismatched with compressed wire bytes fails 401.
		badSig := signedWalletRequest(t, client, http.MethodPost, "/v1/chat/completions", "/v1/chat/completions", "550e8400-e29b-41d4-a716-446655440002", plain)
		badSig.Body = io.NopCloser(bytes.NewReader(compressed))
		badSig.ContentLength = int64(len(compressed))
		badSig.Header.Set("Content-Type", "application/json")
		badSig.Header.Set("Content-Encoding", "gzip")
		rr2 := httptest.NewRecorder()
		h.ServeHTTP(rr2, badSig)
		if rr2.Code != http.StatusUnauthorized {
			t.Fatalf("mismatched sig gzip status=%d want 401 body=%s", rr2.Code, rr2.Body.String())
		}
	})

	t.Run("relay_blind_envelope", func(t *testing.T) {
		h, key, _, _ := newPlaintextGzipTestHarness(t, 64<<10)
		envelope := []byte(`{"version":"` + relayBlindEnvelopeVersionV1 + `","mode":"required"}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(gzipBytes(t, envelope)))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("relay-blind gzip status=%d want 415 body=%s", rr.Code, rr.Body.String())
		}
		assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "request_content_encoding_unsupported", false)
	})
}

func TestSanitizeUpstreamError408RequestBodyTimeout(t *testing.T) {
	// Gateway-authored adapters set TrustGatewayCodes=true and must preserve 408
	// request_body_timeout with retryable=true and canonical wording.
	status, body := sanitizeErrorEnvelopeWithOptions(http.StatusRequestTimeout, []byte(`{"error":{"type":"invalid_request_error","code":"request_body_timeout","message":"timed out talking to http://10.0.0.5:8080/internal","retryable":true}}`), sanitizeErrorOptions{
		TrustGatewayCodes:     true,
		PreserveAdapterFields: true,
	})
	if status != http.StatusRequestTimeout {
		t.Fatalf("trusted status=%d want 408", status)
	}
	assertOpenAIErrorEnvelope(t, body, "request_body_timeout", true)
	if bytes.Contains(body, []byte("10.0.0.5")) {
		t.Fatalf("internal IP leaked in sanitized error: %s", body)
	}

	// Untrusted upstream/coordinator 408 responses (empty body or request_timeout)
	// must NOT be fabricated into retryable request_body_timeout.
	for _, raw := range [][]byte{nil, []byte(`{"error":{"code":"request_timeout","message":"upstream timed out","retryable":false}}`)} {
		status, body = sanitizeUpstreamErrorResponse(http.StatusRequestTimeout, raw, false, false)
		if status == http.StatusRequestTimeout && bytes.Contains(body, []byte("request_body_timeout")) {
			t.Fatalf("untrusted 408 raw=%q rewritten to request_body_timeout: %s", raw, body)
		}
		assertOpenAIErrorEnvelope(t, body, "invalid_request", false)
	}

	// Untrusted mid-stream SSE error frames must NOT pass through request_body_timeout.
	safeCode, _, _, retryable := sanitizeStreamErrorFields("request_body_timeout", "invalid_request_error", "fake upload timeout", nil)
	if safeCode == "request_body_timeout" {
		t.Fatalf("mid-stream request_body_timeout passed through (retryable=%v)", retryable)
	}
}

func TestGzipPreDecodeRateLimitAndConcurrencyCap(t *testing.T) {
	t.Run("concurrency_cap_chat_and_count_tokens", func(t *testing.T) {
		_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Features.AnthropicMessagesEnabled = true
			cfg.Limits.RequestBodyBytes = 64 << 10
		}, WithHTTPClient(noopClient()))
		key := createAccountAndKey(t, store, cfg, "acct_gzip_sem")
		srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(noopClient()))
		srv.gzipDecodeMu.Lock()
		srv.gzipDecodeInFlight = maxConcurrentGzipDecodes
		srv.gzipDecodeMu.Unlock()
		h := srv.Handler()
		payload := gzipBytes(t, []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`))
		for _, tc := range []struct {
			path      string
			anthropic bool
		}{
			{"/v1/chat/completions", false},
			{"/v1/messages/count_tokens", true},
		} {
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s status=%d want 503 body=%s", tc.path, rr.Code, rr.Body.String())
			}
			if rr.Header().Get("Retry-After") != "1" {
				t.Fatalf("%s Retry-After=%q want 1", tc.path, rr.Header().Get("Retry-After"))
			}
			if tc.anthropic {
				assertAnthropicErrorEnvelope(t, rr.Body.Bytes(), "routed_backend_busy", true)
			} else {
				assertOpenAIErrorEnvelope(t, rr.Body.Bytes(), "routed_backend_busy", true)
			}
		}

		// Per-account cap prevents one tenant from consuming all global slots.
		srv.gzipDecodeMu.Lock()
		srv.gzipDecodeInFlight = 0
		srv.gzipDecodeByAccount = map[string]int{}
		srv.gzipDecodeMu.Unlock()
		var rels []func()
		for i := range maxPerAccountGzipDecodes {
			rel, ok := srv.acquireGzipDecodeSlot("acct_a")
			if !ok {
				t.Fatalf("per-account cap mismatch: slot %d of %d refused", i+1, maxPerAccountGzipDecodes)
			}
			rels = append(rels, rel)
		}
		if _, over := srv.acquireGzipDecodeSlot("acct_a"); over {
			t.Fatalf("per-account cap mismatch: slot %d admitted", maxPerAccountGzipDecodes+1)
		}
		relOther, okOther := srv.acquireGzipDecodeSlot("acct_b")
		if !okOther {
			t.Fatal("per-account cap mismatch: another account refused")
		}
		for _, rel := range rels {
			rel()
		}
		relOther()
	})

	t.Run("rate_limited_before_zip_bomb_decode", func(t *testing.T) {
		_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Features.AnthropicMessagesEnabled = true
			cfg.Limits.RequestBodyBytes = 64 << 10
			cfg.Quotas.AccountRequestRatePerSecond = 1
		}, WithHTTPClient(noopClient()))
		key := createAccountAndKey(t, store, cfg, "acct_gzip_rate")
		h := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(noopClient())).Handler()
		bomb := gzipBytes(t, bytes.Repeat([]byte("a"), 128<<10))
		for _, tc := range []struct {
			path      string
			anthropic bool
		}{
			{"/v1/chat/completions", false},
			{"/v1/messages/count_tokens", true},
		} {
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(bomb))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if tc.path == "/v1/chat/completions" && rr.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("first bomb status=%d want 413 body=%s", rr.Code, rr.Body.String())
			}
			if tc.path == "/v1/messages/count_tokens" && rr.Code != http.StatusTooManyRequests {
				t.Fatalf("second bomb status=%d want 429 body=%s", rr.Code, rr.Body.String())
			}
		}
	})
}

func TestCountTokensRejectsGzipForEHBPAndWalletSession(t *testing.T) {
	h, store, _, cfg := newWalletSessionHarness(t, walletInferenceClient())
	apiKey := createAccountAndKey(t, store, cfg, "acct_ct_identity")
	client := registerWalletSessionViaAPI(t, h, cfg, apiKey, "acct_ct_identity", []string{"model-a"})
	compressed := gzipBytes(t, []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`))

	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(compressed))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set(ehbp.EncapsulatedKeyHeader, "AQID")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("count_tokens EHBP gzip status=%d want 415 body=%s", rr.Code, rr.Body.String())
	}
	assertAnthropicErrorEnvelope(t, rr.Body.Bytes(), "request_content_encoding_unsupported", false)

	wreq := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(compressed))
	wreq.Header.Set("Authorization", "Bearer "+client.Bearer)
	wreq.Header.Set("Content-Type", "application/json")
	wreq.Header.Set("Content-Encoding", "gzip")
	wrr := httptest.NewRecorder()
	h.ServeHTTP(wrr, wreq)
	if wrr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("count_tokens wallet gzip status=%d want 415 body=%s", wrr.Code, wrr.Body.String())
	}
	assertAnthropicErrorEnvelope(t, wrr.Body.Bytes(), "request_content_encoding_unsupported", false)
}

func TestResponseWrappersUnwrapForReadDeadline(t *testing.T) {
	base := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: base}
	if sw.Unwrap() != base {
		t.Fatal("statusWriter.Unwrap did not return underlying writer")
	}
	aa := newAnthropicMessagesAdapter(base, "req-1", fixedNow)
	if aa.Unwrap() != base {
		t.Fatal("anthropicMessagesAdapter.Unwrap did not return underlying writer")
	}
	ra := newResponsesAdapter(base, "req-2", fixedNow)
	if ra.Unwrap() != base {
		t.Fatal("responsesAdapter.Unwrap did not return underlying writer")
	}
}

func TestRewriteChatRequestToolCallIDsFastPath(t *testing.T) {
	raw := []byte(`{"model":"model-a","messages":[{"role":"user","content":"tool_call \u0041","x":[1,2,3]}]}`)
	got := rewriteChatRequestToolCallIDs(raw)
	if &got[0] != &raw[0] {
		t.Fatal("expected probe fast path to return original slice without reallocating")
	}
	needsRewrite := []byte(`{"model":"model-a","messages":[{"role":"assistant","tool_calls":[{"id":"call_short","type":"function"}]}]}`)
	rewritten := rewriteChatRequestToolCallIDs(needsRewrite)
	if bytes.Contains(rewritten, []byte(`"call_short"`)) {
		t.Fatalf("expected non-canonical tool call ID to be rewritten: %s", rewritten)
	}
}
