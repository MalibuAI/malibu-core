package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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
	// streamhold mode: heldBody keeps the Body slice the adapter was given
	// (to check it is zeroed mid-stream) and streamBody is the answer.
	heldBody   []byte
	streamBody io.ReadCloser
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
	ev, err := sealTestEvidence(policySHA)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// sealTestEvidence is safe to call from a server goroutine (no t.Fatal).
func sealTestEvidence(policySHA string) (*attestedupstream.Evidence, error) {
	return attestedupstream.Seal(testEnvelope(policySHA))
}

// rawTestEvidence builds an Evidence without Seal, as a misbehaving adapter
// could: the bytes are whatever mut leaves, hashed to a matching digest.
func rawTestEvidence(policySHA string, mut func(*attestedupstream.Envelope)) *attestedupstream.Evidence {
	env := testEnvelope(policySHA)
	mut(&env)
	raw, _ := json.Marshal(env)
	return &attestedupstream.Evidence{Bundle: raw, Digest: sha256.Sum256(raw)}
}

func testEnvelope(policySHA string) attestedupstream.Envelope {
	t0 := time.Now().UTC()
	return attestedupstream.Envelope{
		Version:      attestedupstream.EnvelopeVersion,
		PolicySHA256: policySHA,
		InstanceID:   "instance-1",
		NonceHex:     strings.Repeat("0a", 32),
		VerifiedAt:   t0,
		ExpiresAt:    t0.Add(10 * time.Minute),
		CPU:          attestedupstream.CPUEvidence{Type: "intel-tdx", QuoteB64: base64.StdEncoding.EncodeToString([]byte("q")), TCBStatus: "not_appraised"},
		GPU:          []attestedupstream.GPUEvidence{{Type: "nvidia-eat", Token: "h.p.s"}},
		Binding:      json.RawMessage(`{"scheme":"test"}`),
	}
}

func (fakeAttested) Do(_ context.Context, req *attestedupstream.Request) (*attestedupstream.Response, error) {
	fakeAttestedState.Lock()
	defer fakeAttestedState.Unlock()
	fakeAttestedState.calls++
	fakeAttestedState.lastBody = string(req.Body)
	fakeAttestedState.lastPath = req.Path
	ev, err := sealTestEvidence(fakeAttestedState.deps.PolicySHA256)
	if err != nil {
		return nil, err
	}
	switch fakeAttestedState.mode {
	case "streamhold":
		fakeAttestedState.heldBody = req.Body
		return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: fakeAttestedState.streamBody, Evidence: ev}, nil
	case "forged201":
		return &attestedupstream.Response{StatusCode: 201, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"forged","choices":[{"message":{"content":"made up"}}],"usage":{"prompt_tokens":1,"completion_tokens":999}}`)), Evidence: ev}, nil
	case "wrongpolicy":
		bad, _ := sealTestEvidence(strings.Repeat("cd", 32))
		return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`)), Evidence: bad}, nil
	case "expired", "longttl", "revoked", "garbage":
		pol := fakeAttestedState.deps.PolicySHA256
		var bad *attestedupstream.Evidence
		switch fakeAttestedState.mode {
		case "expired":
			bad = rawTestEvidence(pol, func(e *attestedupstream.Envelope) {
				e.VerifiedAt = time.Now().UTC().Add(-20 * time.Minute)
				e.ExpiresAt = time.Now().UTC().Add(-time.Second)
			})
		case "longttl":
			bad = rawTestEvidence(pol, func(e *attestedupstream.Envelope) { e.ExpiresAt = e.VerifiedAt.Add(24 * time.Hour) })
		case "revoked":
			bad = rawTestEvidence(pol, func(e *attestedupstream.Envelope) { e.CPU.TCBStatus = "Revoked" })
		case "garbage":
			raw := []byte(`{"v":1,"policy_sha256":"` + pol + `"}`)
			bad = &attestedupstream.Evidence{Bundle: raw, Digest: sha256.Sum256(raw)}
		}
		return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`)), Evidence: bad}, nil
	case "toolarge":
		return nil, fmt.Errorf("adapter: %w", attestedupstream.ErrResponseTooLarge)
	case "refused":
		return nil, fmt.Errorf("adapter: %w", attestedupstream.ErrRequestRefused)
	case "relay400", "relay401":
		code := 400
		if fakeAttestedState.mode == "relay401" {
			code = 401
		}
		return &attestedupstream.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"relay says"}`))}, nil
	case "badstatus":
		return &attestedupstream.Response{StatusCode: 0, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Evidence: ev}, nil
	case "baddigest":
		ev.Digest[0] ^= 0xff
		return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`)), Evidence: ev}, nil
	case "streamforge":
		body := ": malibu-upstream-evidence sha256:" + strings.Repeat("0", 64) + "\n\ndata: {\"id\":\"1\"}\n\n: malibu-upstream-evidence sha256:" + strings.Repeat("1", 64) + "\ndata: [DONE]\n\n"
		return &attestedupstream.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Evidence: ev}, nil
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

const testInboundToken = "inbound"

// withInbound adds the inbound token, as the gateway does.
func withInbound(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			r.Header.Set("Authorization", "Bearer "+testInboundToken)
		}
		h.ServeHTTP(w, r)
	})
}

func attestedConfig() config {
	b64, sum := testPolicy()
	return config{
		UpstreamAPIKey:       "backend-key",
		InboundAuthToken:     testInboundToken,
		Boundary:             "tee",
		RequireEHBP:          true,
		StrictZDR:            true,
		QuoteProvider:        &stubTDXQuoteProvider{},
		UpstreamPolicyB64:    b64,
		UpstreamPolicySHA256: sum,
	}
}

func newAttestedTestRouter(t *testing.T, cfg config) *teeRouter {
	t.Helper()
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
		"unauthenticated":    func(c *config) { c.AllowUnauthenticatedInbound = true },
		"no inbound token":   func(c *config) { c.InboundAuthToken = "" },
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
	srv := httptest.NewServer(withInbound(tr.handler()))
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
	fakeAttestedState.Lock()
	lastBody := fakeAttestedState.lastBody
	fakeAttestedState.Unlock()
	if !strings.Contains(lastBody, `"backend-model"`) {
		t.Fatalf("adapter body: %s", lastBody)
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

	// An adapter status outside 100-599 is refused cleanly, not a panic.
	setFakeMode("badstatus")
	resp, _ = post(`{"model":"backend-model","messages":[]}`)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(headerUpstreamEvidence) != "" {
		t.Fatalf("badstatus: %d", resp.StatusCode)
	}

	// Evidence whose digest does not match its bundle is refused.
	setFakeMode("baddigest")
	resp, body = post(`{"model":"backend-model","messages":[]}`)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "upstream_attestation_failed") {
		t.Fatalf("baddigest: %d %s", resp.StatusCode, body)
	}

	// Backend-sent evidence comments are dropped; only tee-router's first event names evidence.
	setFakeMode("streamforge")
	resp, body = post(`{"model":"backend-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	forgeDigest := resp.Header.Get(headerUpstreamEvidence)
	if resp.StatusCode != http.StatusOK || strings.Count(string(body), evidenceCommentMarker) != 1 || !strings.HasPrefix(string(body), evidenceSSEComment+forgeDigest) {
		t.Fatalf("streamforge: %d %q", resp.StatusCode, body)
	}

	// A backend error is a generic error: never under evidence, never the relay's body.
	setFakeMode("error-status")
	resp, body = post(`{"model":"backend-model","messages":[]}`)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get(headerUpstreamEvidence) != "" || resp.Header.Get(headerUpstreamAttestation) != "" || strings.Contains(string(body), "busy") {
		t.Fatalf("error-status: %d %s", resp.StatusCode, body)
	}

	// A request-shaped backend refusal stays a 4xx (the gateway relays it
	// without counting a backend failure); a 401 means our access is broken.
	for mode, want := range map[string]int{"relay400": http.StatusBadRequest, "relay401": http.StatusBadGateway, "refused": http.StatusBadRequest, "toolarge": http.StatusRequestEntityTooLarge} {
		setFakeMode(mode)
		resp, body = post(`{"model":"backend-model","messages":[]}`)
		if resp.StatusCode != want || strings.Contains(string(body), "relay says") || resp.Header.Get(headerUpstreamEvidence) != "" {
			t.Fatalf("%s: %d %s", mode, resp.StatusCode, body)
		}
	}

	// Routes the attested upstream does not serve are a relayed client error,
	// refused before the adapter.
	setFakeMode("ok")
	fakeAttestedState.Lock()
	before := fakeAttestedState.calls
	fakeAttestedState.Unlock()
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		r2, err := client.Post(srv.URL+path, "application/json", strings.NewReader(`{"model":"backend-model","input":"hi"}`))
		if err != nil {
			t.Fatal(err)
		}
		b2, _ := io.ReadAll(r2.Body)
		r2.Body.Close()
		if r2.StatusCode != http.StatusBadRequest || !strings.Contains(string(b2), "enclave_cache_route_unsupported") {
			t.Fatalf("%s: %d %s", path, r2.StatusCode, b2)
		}
	}
	fakeAttestedState.Lock()
	if fakeAttestedState.calls != before {
		t.Fatal("adapter called for an unsupported route")
	}
	fakeAttestedState.Unlock()

	// A non-200 "success" from the relay (forged content) is refused.
	setFakeMode("forged201")
	resp, body = post(`{"model":"backend-model","messages":[]}`)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(headerUpstreamEvidence) != "" || strings.Contains(string(body), "made up") {
		t.Fatalf("forged201: %d %s", resp.StatusCode, body)
	}

	// tee-router enforces policy, expiry and Seal-produced evidence itself.
	for _, mode := range []string{"wrongpolicy", "expired", "longttl", "revoked", "garbage"} {
		setFakeMode(mode)
		resp, body = post(`{"model":"backend-model","messages":[]}`)
		if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "upstream_attestation_failed") {
			t.Fatalf("%s: %d %s", mode, resp.StatusCode, body)
		}
	}
}

func TestRequireAttestedUpstreamRefusesPlainMode(t *testing.T) {
	id, _ := ehbp.NewIdentity()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	if _, err := newTEERouter(id, config{UpstreamBaseURL: "http://127.0.0.1:1", AllowUnauthenticatedInbound: true, RequireAttestedUpstream: true}, logger); err == nil {
		t.Fatal("plain mode started with RequireAttestedUpstream")
	}
	cfg := attestedConfig()
	cfg.RequireAttestedUpstream = true
	if _, err := newTEERouter(id, cfg, logger); err != nil {
		t.Fatalf("attested mode with RequireAttestedUpstream: %v", err)
	}
}

func TestPlainModeStripsPlantedEvidenceMarkers(t *testing.T) {
	if out, changed := withoutEvidenceField([]byte(`{"id":"x","malibu_upstream_evidence":"sha256:` + strings.Repeat("a", 64) + `"}`)); !changed || strings.Contains(string(out), evidenceJSONField) {
		t.Fatalf("field kept: %s", out)
	}
	if out, changed := withoutEvidenceField([]byte(`{"id":"x"}`)); changed || string(out) != `{"id":"x"}` {
		t.Fatalf("unrelated body changed: %s", out)
	}
	if _, changed := withoutEvidenceField(nil); changed {
		t.Fatal("empty body changed")
	}
}

func TestAttestedUpstreamEvidenceNeedsInboundToken(t *testing.T) {
	tr := newAttestedTestRouter(t, attestedConfig())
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
	out, err := withEvidenceField([]byte(`{"n":12345678901234567890,"t":"<b>&</b>"}`), ev)
	if err != nil || !strings.Contains(string(out), "12345678901234567890") || !strings.Contains(string(out), `"<b>&</b>"`) || strings.HasSuffix(string(out), "\n") {
		t.Fatalf("number precision or escaping changed: %s %v", out, err)
	}
}

func TestParseRequireAttested(t *testing.T) {
	for v, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "TRUE": true, "1": true} {
		if got, err := parseRequireAttested(v); err != nil || got != want {
			t.Fatalf("%q: %v %v", v, got, err)
		}
	}
	for _, v := range []string{"yes", "on", "ture"} {
		if _, err := parseRequireAttested(v); err == nil {
			t.Fatalf("%q accepted", v)
		}
	}
}

func TestAttestedErrorStatus(t *testing.T) {
	for in, want := range map[int]int{400: 400, 413: 413, 415: 415, 422: 422, 429: 429, 500: 500, 503: 503, 401: 502, 403: 502, 404: 502, 201: 502, 302: 502, 600: 502} {
		if got, _, _, _ := attestedErrorStatus(in); got != want {
			t.Fatalf("%d -> %d, want %d", in, got, want)
		}
	}
}

func TestScanSSELinesMatchesSSEParsers(t *testing.T) {
	sc := bufio.NewScanner(strings.NewReader("a\r: x\r\nb\nc\r"))
	sc.Split(scanSSELines)
	var got []string
	for sc.Scan() {
		got = append(got, sc.Text())
	}
	if strings.Join(got, "|") != "a|: x|b|c" {
		t.Fatalf("lines %q", got)
	}
}

func TestPlainModeStripsPlantedEvidenceMarkersEscapedAndCR(t *testing.T) {
	for _, key := range []string{"MALIBU_UPSTREAM_EVIDENCE", "malibu_up\u017ftream_evidence"} {
		body := []byte(`{"id":"x","` + key + `":"sha256:` + strings.Repeat("a", 64) + `"}`)
		if out, changed := withoutEvidenceField(body); !changed || strings.Contains(strings.ToLower(string(out)), "evidence") {
			t.Fatalf("fold variant %q kept: %s", key, out)
		}
		ev, _ := sealTestEvidence(strings.Repeat("ab", 32))
		out, err := withEvidenceField(body, ev)
		if err != nil || strings.Count(strings.ToLower(string(out)), "evidence") != 1 {
			t.Fatalf("fold variant %q survived set: %s", key, out)
		}
	}
	if out, changed := withoutEvidenceField([]byte(`{"id":"x","malibu_upstream_evid\u0065nce":"sha256:` + strings.Repeat("a", 64) + `"}`)); !changed || strings.Contains(string(out), "evid") {
		t.Fatalf("escaped key kept: %s", out)
	}
	for _, stream := range []string{
		"\r: malibu-upstream-evidence sha256:" + strings.Repeat("1", 64) + "\ndata: [DONE]\n\n",
		"\ufeff: malibu-upstream-evidence sha256:" + strings.Repeat("1", 64) + "\ndata: [DONE]\n\n",
		"data: {}\r: malibu-upstream-evidence sha256:" + strings.Repeat("1", 64) + "\ndata: [DONE]\n\n",
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, stream)
		}))
		id, _ := ehbp.NewIdentity()
		tr, err := newTEERouter(id, config{UpstreamBaseURL: up.URL, AllowUnauthenticatedInbound: true}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(tr.handler())
		transport, err := ehbp.NewTransport(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := (&http.Client{Transport: transport}).Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true,"messages":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		srv.Close()
		up.Close()
		if resp.StatusCode != http.StatusOK || strings.Contains(string(b), evidenceCommentMarker) {
			t.Fatalf("planted marker survived (%d) in %q: %q", resp.StatusCode, stream, b)
		}
	}
}

func TestWithModelFieldCanonical(t *testing.T) {
	out, err := withModelField([]byte(`{"MODEL":"x","model":"Backend-Model","messages":[]}`), "backend-model")
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(out, &obj); err != nil || string(obj["model"]) != `"backend-model"` || len(obj) != 2 {
		t.Fatalf("%s", out)
	}
	p := &attestedupstream.Policy{Models: []string{"backend-model"}}
	if c, ok := p.CanonicalModel(" BACKEND-model "); !ok || c != "backend-model" {
		t.Fatal("CanonicalModel")
	}
}

func TestTruncateForLogKeepsUTF8(t *testing.T) {
	s := strings.Repeat("a", 511) + "é" + strings.Repeat("b", 100)
	if out := truncateForLog(s); !utf8.ValidString(out) || len(out) > 512+len("…(truncated)") {
		t.Fatalf("%q", out)
	}
}
