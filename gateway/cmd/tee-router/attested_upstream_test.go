package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/attestedupstream"
)

const testAdapterName = "tee-router-test-attested"

// fakeAttested is the adapter registered for these tests. Its behaviour is
// set per test through fakeAttestedState.
type fakeAttested struct{}

var fakeAttestedState struct {
	sync.Mutex
	mode     string // "ok", "none", "noevidence", "error-status"
	calls    int
	lastBody string
	lastPath string
	cfg      string
	deps     attestedupstream.Deps
}

func init() {
	attestedupstream.Register(testAdapterName, func(cfg json.RawMessage, deps attestedupstream.Deps) (attestedupstream.Upstream, error) {
		fakeAttestedState.Lock()
		fakeAttestedState.cfg = string(cfg)
		fakeAttestedState.deps = deps
		fakeAttestedState.Unlock()
		return fakeAttested{}, nil
	})
}

func testEvidence(t *testing.T, policySHA string) *attestedupstream.Evidence {
	t.Helper()
	t0 := time.Now().UTC()
	ev, err := attestedupstream.Seal(attestedupstream.Envelope{
		Version:      attestedupstream.EnvelopeVersion,
		PolicySHA256: policySHA,
		InstanceID:   "instance-1",
		NonceHex:     strings.Repeat("0a", 32),
		VerifiedAt:   t0,
		ExpiresAt:    t0.Add(10 * time.Minute),
		CPU:          attestedupstream.CPUEvidence{Type: "intel-tdx", QuoteB64: base64.StdEncoding.EncodeToString([]byte("q"))},
		GPU:          []attestedupstream.GPUEvidence{{Type: "nvidia-eat", Token: "h.p.s"}},
		Binding:      json.RawMessage(`{"scheme":"test"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

var testEvidenceT *testing.T

func (fakeAttested) Do(_ context.Context, req *attestedupstream.Request) (*attestedupstream.Response, error) {
	fakeAttestedState.Lock()
	defer fakeAttestedState.Unlock()
	fakeAttestedState.calls++
	fakeAttestedState.lastBody = string(req.Body)
	fakeAttestedState.lastPath = req.Path
	ev := testEvidence(testEvidenceT, fakeAttestedState.deps.PolicySHA256)
	switch fakeAttestedState.mode {
	case "none":
		return nil, attestedupstream.ErrNoAttestedInstance
	case "noevidence":
		return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`))}, nil
	case "error-status":
		return &attestedupstream.Response{StatusCode: 429, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"busy"}`)), Evidence: ev}, nil
	}
	if req.Stream {
		body := "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
		return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Evidence: ev}, nil
	}
	// The backend tries to plant its own evidence field; tee-router must overwrite it.
	body := `{"id":"c1","object":"chat.completion","malibu_upstream_evidence":"sha256:forged","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`
	return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Evidence: ev}, nil
}

func testPolicy() (b64, sum string) {
	doc := `{"version":1,"adapter":"` + testAdapterName + `","models":["backend-model"],"config":{"secret_backend":"x"}}`
	s := sha256.Sum256([]byte(doc))
	return base64.StdEncoding.EncodeToString([]byte(doc)), hex.EncodeToString(s[:])
}

func attestedConfig() config {
	b64, sum := testPolicy()
	return config{
		UpstreamAPIKey:              "backend-key",
		AllowUnauthenticatedInbound: true,
		Boundary:                    "tee",
		RequireEHBP:                 true,
		StrictZDR:                   true,
		QuoteProvider:               &stubTDXQuoteProvider{},
		UpstreamPolicyB64:           b64,
		UpstreamPolicySHA256:        sum,
	}
}

func newAttestedTestRouter(t *testing.T, cfg config) *teeRouter {
	t.Helper()
	testEvidenceT = t
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	tr, err := newTEERouter(id, cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newTEERouter: %v", err)
	}
	return tr
}

func TestAttestedUpstreamStartupRefusals(t *testing.T) {
	id, _ := ehbp.NewIdentity()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	cases := map[string]func(*config){
		"sha only":          func(c *config) { c.UpstreamPolicyB64 = "" },
		"policy only":       func(c *config) { c.UpstreamPolicySHA256 = "" },
		"sha mismatch":      func(c *config) { c.UpstreamPolicySHA256 = strings.Repeat("0", 64) },
		"bad base64":        func(c *config) { c.UpstreamPolicyB64 = "!!" },
		"plaintext url too": func(c *config) { c.UpstreamBaseURL = "https://backend.example" },
		"proxy boundary":    func(c *config) { c.Boundary = "proxy" },
		"no quote source":   func(c *config) { c.QuoteProvider = nil },
		"ehbp optional":     func(c *config) { c.RequireEHBP = false },
		"zdr off":           func(c *config) { c.StrictZDR = false },
		"route snapshot": func(c *config) {
			c.RouteSnapshotPath = "/tmp/x"
			c.RouteSnapshotPublicKeysJSON = `{"k":"` + base64.StdEncoding.EncodeToString(make([]byte, 32)) + `"}`
		},
		"enclave cache":      func(c *config) { c.EnclaveCache = "vllm-salt" },
		"adapter not linked": func(c *config) { setPolicy(c, `{"version":1,"adapter":"absent","models":["m"],"config":{}}`) },
	}
	for name, mut := range cases {
		cfg := attestedConfig()
		mut(&cfg)
		if _, err := newTEERouter(id, cfg, logger); err == nil {
			t.Errorf("%s: started", name)
		} else if strings.Contains(err.Error(), "secret_backend") || strings.Contains(err.Error(), "absent") {
			t.Errorf("%s: error leaks policy content: %v", name, err)
		}
	}
}

func setPolicy(c *config, doc string) {
	s := sha256.Sum256([]byte(doc))
	c.UpstreamPolicyB64 = base64.StdEncoding.EncodeToString([]byte(doc))
	c.UpstreamPolicySHA256 = hex.EncodeToString(s[:])
}

func setFakeMode(mode string) {
	fakeAttestedState.Lock()
	fakeAttestedState.mode = mode
	fakeAttestedState.calls = 0
	fakeAttestedState.Unlock()
}

func fakeCalls() int {
	fakeAttestedState.Lock()
	defer fakeAttestedState.Unlock()
	return fakeAttestedState.calls
}

func TestAttestedUpstreamServesWithEvidence(t *testing.T) {
	tr := newAttestedTestRouter(t, attestedConfig())
	fakeAttestedState.Lock()
	if fakeAttestedState.deps.APIKey != "backend-key" || fakeAttestedState.cfg != `{"secret_backend":"x"}` || fakeAttestedState.deps.HTTP == nil {
		t.Fatalf("adapter inputs: cfg=%q deps=%+v", fakeAttestedState.cfg, fakeAttestedState.deps)
	}
	fakeAttestedState.Unlock()
	srv := httptest.NewServer(tr.handler())
	defer srv.Close()

	// Plaintext is refused before the adapter is reached.
	setFakeMode("ok")
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"backend-model"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || fakeCalls() != 0 {
		t.Fatalf("plaintext: status %d calls %d", resp.StatusCode, fakeCalls())
	}

	transport, err := ehbp.NewTransport(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: transport}
	post := func(body string) (*http.Response, []byte) {
		t.Helper()
		resp, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// Non-streaming: the evidence digest is inside the encrypted body and
	// overwrites the backend's forged field.
	resp, body := post(`{"model":"backend-model","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	digest := resp.Header.Get(headerUpstreamEvidence)
	if resp.Header.Get(headerUpstreamAttestation) != upstreamAttestedValue || !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("headers: %v", resp.Header)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("body: %v %s", err, body)
	}
	if obj[evidenceJSONField] != digest {
		t.Fatalf("in-body evidence %v, header %s", obj[evidenceJSONField], digest)
	}
	if !strings.Contains(fakeAttestedState.lastBody, `"backend-model"`) {
		t.Fatalf("adapter body: %s", fakeAttestedState.lastBody)
	}

	// The bundle is fetchable by digest and hashes to it.
	evResp, err := http.Get(srv.URL + evidencePathPrefix + digest)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := io.ReadAll(evResp.Body)
	evResp.Body.Close()
	sum := sha256.Sum256(bundle)
	if evResp.StatusCode != http.StatusOK || "sha256:"+hex.EncodeToString(sum[:]) != digest {
		t.Fatalf("evidence fetch: %d", evResp.StatusCode)
	}
	_, policySHA := testPolicy()
	if evResp.Header.Get(headerUpstreamPolicy) != policySHA || !strings.Contains(string(bundle), policySHA) {
		t.Fatal("policy hash missing from evidence")
	}
	for path, want := range map[string]int{
		evidencePathPrefix + "sha256:" + strings.Repeat("0", 64): http.StatusNotFound,
		evidencePathPrefix + "nothex":                            http.StatusBadRequest,
	} {
		r, _ := http.Get(srv.URL + path)
		r.Body.Close()
		if r.StatusCode != want {
			t.Errorf("%s: %d want %d", path, r.StatusCode, want)
		}
	}

	// Streaming: the first event is the evidence comment.
	resp, body = post(`{"model":"backend-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	streamDigest := resp.Header.Get(headerUpstreamEvidence)
	if resp.StatusCode != http.StatusOK || streamDigest == "" || !strings.HasPrefix(string(body), evidenceSSEComment+streamDigest+"\n\n") {
		t.Fatalf("stream: %d %q", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("stream missing DONE: %q", body)
	}

	// A model outside the policy never reaches the adapter.
	setFakeMode("ok")
	resp, _ = post(`{"model":"other-model","messages":[]}`)
	if resp.StatusCode != http.StatusBadRequest || fakeCalls() != 0 {
		t.Fatalf("other model: %d calls %d", resp.StatusCode, fakeCalls())
	}

	// No verified instance: 502, fail closed.
	setFakeMode("none")
	resp, body = post(`{"model":"backend-model","messages":[]}`)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "upstream_attestation_failed") {
		t.Fatalf("none: %d %s", resp.StatusCode, body)
	}

	// A success without evidence is refused.
	setFakeMode("noevidence")
	resp, body = post(`{"model":"backend-model","messages":[]}`)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(headerUpstreamAttestation) != "" {
		t.Fatalf("noevidence: %d %s", resp.StatusCode, body)
	}

	// A backend error after attestation is relayed, still under evidence.
	setFakeMode("error-status")
	resp, _ = post(`{"model":"backend-model","messages":[]}`)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get(headerUpstreamEvidence) == "" {
		t.Fatalf("error-status: %d", resp.StatusCode)
	}
}

func TestAttestedUpstreamEvidenceNeedsInboundToken(t *testing.T) {
	cfg := attestedConfig()
	cfg.AllowUnauthenticatedInbound = false
	cfg.InboundAuthToken = "inbound"
	tr := newAttestedTestRouter(t, cfg)
	srv := httptest.NewServer(tr.handler())
	defer srv.Close()
	r, _ := http.Get(srv.URL + evidencePathPrefix + "sha256:" + strings.Repeat("0", 64))
	r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("got %d", r.StatusCode)
	}
}

func TestPlainModeHasNoEvidenceEndpoint(t *testing.T) {
	id, _ := ehbp.NewIdentity()
	tr, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:1", AllowUnauthenticatedInbound: true}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(tr.handler())
	defer srv.Close()
	r, _ := http.Get(srv.URL + evidencePathPrefix + "sha256:" + strings.Repeat("0", 64))
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("got %d", r.StatusCode)
	}
}

func TestWithEvidenceFieldRefusesNonObjects(t *testing.T) {
	ev := testEvidence(t, strings.Repeat("ab", 32))
	for _, raw := range []string{`[]`, `"x"`, `{"a":1} {}`, `nope`} {
		if _, err := withEvidenceField([]byte(raw), ev); err == nil {
			t.Errorf("%s accepted", raw)
		}
	}
	out, err := withEvidenceField([]byte(`{"n":12345678901234567890}`), ev)
	if err != nil || !strings.Contains(string(out), "12345678901234567890") {
		t.Fatalf("number precision lost: %s %v", out, err)
	}
}
