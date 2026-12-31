package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

// gatedRaw sends reqJSON as a gated request to an upstream answering with
// a fixed status and body, and returns what the gated client gets.
func gatedRaw(t *testing.T, status int, ctype, upBody, reqJSON string) (int, string) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.WriteHeader(status)
		fmt.Fprint(w, upBody)
	}))
	t.Cleanup(upstream.Close)
	guardSrv := httptest.NewServer(&fakeGuard{})
	t.Cleanup(guardSrv.Close)
	id, _ := ehbp.NewIdentity()
	router, err := newTEERouter(id, config{UpstreamBaseURL: upstream.URL, UpstreamAPIKey: "k", AllowUnauthenticatedInbound: true, RequireEHBP: true,
		ClassifierURL: guardSrv.URL, GateProvisional: true}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(router.handler())
	t.Cleanup(srv.Close)
	tr, _ := ehbp.NewTransport(srv.URL)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(reqJSON))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(gatedkey.HopHeader, "1")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// An upstream error reaches a gated client with its status and a fixed
// body tee-router writes, never the upstream's bytes.
func TestGatedUpstreamErrorBodyIsFixed(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		got, body := gatedRaw(t, status, "application/json", `{"error":{"message":"model said: BLOCKME unchecked text"}}`, reqBody)
		if got != status || strings.Contains(body, "BLOCKME") || !strings.Contains(body, `"upstream_error"`) {
			t.Errorf("upstream %d: client got %d %q", status, got, body)
		}
	}
	if _, body := gatedRaw(t, 200, "application/json", `{"choices":[{"message":{"role":"assistant","content":"BLOCKME"}}]}`, reqBody); strings.Contains(body, "BLOCKME") {
		t.Errorf("non-stream 200 leaked: %q", body)
	}
}

// Free text outside the messages is refused before anything goes upstream.
func TestGatedFreeTextFieldsRefused(t *testing.T) {
	rig := newGateRig(t, []string{
		chunk("content", "ok", `{"prompt_tokens":1,"completion_tokens":1}`),
		finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`),
	})
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":true,"reasoning_effort":"high. BLOCKME instructions"}`,
		`{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":true,"stop":["BLOCKME"]}`,
	} {
		res := rig.send(t, body)
		if res.status != http.StatusBadRequest || res.code != gatedkey.CodeParameterUnsupported {
			t.Errorf("%s: %d %q", body, res.status, res.code)
		}
	}
	if rig.upstreamCalls.Load() != 0 {
		t.Fatal("refused request reached upstream")
	}
}

// No upstream chunk shape gets unchecked text to the client.
func TestGatedOddChunksDoNotLeak(t *testing.T) {
	cases := map[string][]string{
		"second choice":  {`{"choices":[{"index":0,"delta":{"content":"ok "}},{"index":1,"delta":{"content":"BLOCKME"}}]}`, finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`)},
		"message field":  {`{"choices":[{"index":0,"message":{"content":"BLOCKME"},"text":"BLOCKME","delta":{"Content":"BLOCKME","thinking":"BLOCKME"}}]}`, finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`)},
		"split word":     {chunk("content", "BLO", ""), chunk("reasoning_content", "x", ""), chunk("content", "CKME", ""), finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`)},
		"escaped":        {`{"choices":[{"index":0,"delta":{"content":"BLOCK\u004dE"}}]}`, finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`)},
		"finish carries": {`{"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"BLOCKME"}]}`},
	}
	for name, chunks := range cases {
		res := newGateRig(t, chunks).send(t, reqBody)
		if raw := fmt.Sprint(res.events); strings.Contains(raw, "BLOCK") {
			t.Errorf("%s: leak: %s", name, raw)
		}
	}
}

// An oversized gated request is refused as too long at once, with no
// classifier or upstream call.
func TestGatedOversizedRequestRefusedFast(t *testing.T) {
	rig := newGateRig(t, []string{finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`)})
	body := `{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("ab(1) ", 20000) + `"}],"stream":true}`
	start := time.Now()
	res := rig.send(t, body)
	if res.status != http.StatusBadRequest || res.code != gatedkey.CodeContextTooLong || rig.upstreamCalls.Load() != 0 || rig.guard.count() != 0 {
		t.Fatalf("status %d code %q upstream %d classifier %d", res.status, res.code, rig.upstreamCalls.Load(), rig.guard.count())
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("refusal took %v", d)
	}
}
