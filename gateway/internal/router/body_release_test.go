package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
)

// heldStreamUpstream is a routed upstream. Each request is read whole and
// recorded. statusFor picks the answer per hit: a non-200 status is written
// as an error; 200 on a stream request sends one token event and then holds
// the stream open until release (or the request ends); 200 otherwise answers
// JSON at once. holdOnly, when set, makes the upstream never answer at all
// until release (a hedge loser).
type heldStreamUpstream struct {
	*httptest.Server
	gate      chan struct{}
	once      sync.Once
	mu        sync.Mutex
	bodies    [][]byte
	statusFor func(hit int) int
	holdOnly  bool
	// holdFirst holds every request before it answers, until release.
	holdFirst bool
}

func newHeldStreamUpstream(t *testing.T, statusFor func(hit int) int) *heldStreamUpstream {
	t.Helper()
	u := &heldStreamUpstream{gate: make(chan struct{}), statusFor: statusFor}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		hit := len(u.bodies)
		u.bodies = append(u.bodies, body)
		u.mu.Unlock()
		if u.holdFirst {
			select {
			case <-u.gate:
			case <-r.Context().Done():
				return
			}
		}
		if u.holdOnly {
			select {
			case <-u.gate:
			case <-r.Context().Done():
			}
			return
		}
		st := http.StatusOK
		if u.statusFor != nil {
			st = u.statusFor(hit)
		}
		if st != http.StatusOK {
			w.WriteHeader(st)
			_, _ = io.WriteString(w, `{"error":{"message":"upstream failed"}}`)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, routedTestJSON)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"u\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-u.gate:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: {\"id\":\"u\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"id\":\"u\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(func() {
		u.release()
		u.Close()
	})
	return u
}

func (u *heldStreamUpstream) release() { u.once.Do(func() { close(u.gate) }) }

// clearReceived forgets the recorded bodies.
func (u *heldStreamUpstream) clearReceived() {
	u.mu.Lock()
	u.bodies = nil
	u.mu.Unlock()
}

func (u *heldStreamUpstream) received() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([][]byte(nil), u.bodies...)
}

// bodyReleaseLimits makes a routed 1.5 MiB chat body fit alone but not
// twice: before commit a request holds its body plus its copies (the parsed
// prompt and the upstream payload), 4.5 MiB.
func bodyReleaseLimits(c *config.Config) {
	c.Limits.RequestBodyBytes = 2 << 20
	c.Limits.InflightRequestBodyBytes = 6 << 20
}

// ehbpReleaseLimits makes a sealed 1.5 MiB body (charged once: the gateway
// does not parse it) fit alone but not twice.
func ehbpReleaseLimits(c *config.Config) {
	c.Limits.RequestBodyBytes = 2 << 20
	c.Limits.InflightRequestBodyBytes = 2 << 20
}

// routedRetained is what a committed routed chat stream keeps charged: its
// body but the one user message carrying content (chatRequest.promptBytes).
func routedRetained(body, content string) int64 {
	return int64(len(body) - len(`{"role":"user","content":"`+content+`"}`))
}

type bodyReleaseHarness struct {
	srv *Server
	gw  *httptest.Server
	key string
	// otherKey belongs to a second account, so its requests are not held to
	// the first account's share of the budget.
	otherKey string
}

func newRoutedBodyReleaseHarness(t *testing.T, mutate func(*config.RouterBackendConfig), targets ...string) bodyReleaseHarness {
	t.Helper()
	coord, _, _, _ := newAdaptiveTestCoordServer(t)
	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, targets[0])(c)
		bodyReleaseLimits(c)
		m := &c.RouterBackend.Models[0]
		if len(targets) > 1 {
			for _, u := range targets {
				m.Upstreams = append(m.Upstreams, config.RouterBackendUpstreamConfig{BaseURL: u, APIKey: "k", UpstreamID: m.UpstreamID})
			}
		}
		if mutate != nil {
			mutate(&c.RouterBackend)
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_body_release")
	otherKey := createAccountAndKey(t, store, cfg, "acct_body_release_other")
	gw := httptest.NewServer(h)
	t.Cleanup(gw.Close)
	return bodyReleaseHarness{srv: srv, gw: gw, key: key, otherKey: otherKey}
}

func (h bodyReleaseHarness) post(t *testing.T, body string) *http.Response {
	t.Helper()
	return h.postAs(t, h.key, body)
}

func (h bodyReleaseHarness) postAs(t *testing.T, key, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.gw.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (h bodyReleaseHarness) budgetUsed() int64 { return h.srv.requestBodyBudget.used.Load() }

// readFirstEvent returns once the first data event of a 200 stream arrived:
// the answer is committed and the upstream is holding the stream open.
func readFirstEvent(t *testing.T, resp *http.Response) *bufio.Reader {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream status %d body %s", resp.StatusCode, b)
	}
	br := bufio.NewReader(resp.Body)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading stream: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			return br
		}
	}
}

func waitBudgetUsed(t *testing.T, h bodyReleaseHarness, want int64, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for h.budgetUsed() != want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: request-body budget holds %d bytes, want %d", what, h.budgetUsed(), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func finishStream(t *testing.T, br *bufio.Reader) {
	t.Helper()
	rest, _ := io.ReadAll(br)
	if !bytes.Contains(rest, []byte("[DONE]")) {
		t.Fatalf("stream did not finish: %q", rest)
	}
}

var releaseTestContent = strings.Repeat("a", 3<<19) // 1.5 MiB

// A committed routed stream gives its body back to the request-body budget
// while it is still streaming, so a second large request fits. Before this
// change the body stayed charged until the stream ended and the second
// request was refused with 503 gateway_busy.
func TestRoutedStreamReleasesRequestBodyBudgetWhileStreaming(t *testing.T) {
	up := newHeldStreamUpstream(t, nil)
	h := newRoutedBodyReleaseHarness(t, nil, up.URL)

	a := h.post(t, routedTestBody(true, releaseTestContent))
	defer a.Body.Close()
	br := readFirstEvent(t, a)
	waitBudgetUsed(t, h, routedRetained(routedTestBody(true, releaseTestContent), releaseTestContent), "routed stream open")

	// The same account: its committed stream keeps only a few bytes, and a
	// large request with its copies still fits its share.
	b := h.post(t, routedTestBody(false, releaseTestContent))
	bBody, _ := io.ReadAll(b.Body)
	b.Body.Close()
	if b.StatusCode != http.StatusOK {
		t.Fatalf("second request while the first streams: status %d body %s", b.StatusCode, bBody)
	}
	got := up.received()
	if len(got) != 2 || !bytes.Contains(got[0], []byte(releaseTestContent)) {
		t.Fatalf("upstream got %d requests; first carries the prompt: %v", len(got), len(got) > 0 && bytes.Contains(got[0], []byte(releaseTestContent)))
	}
	up.release()
	finishStream(t, br)
	waitBudgetUsed(t, h, 0, "after both requests")
}

// A failover attempt still sends the whole body: the body is given back
// only once the second upstream's answer is committed.
func TestRoutedFailoverSendsIntactBodyBeforeRelease(t *testing.T) {
	first := newHeldStreamUpstream(t, func(int) int { return http.StatusBadGateway })
	second := newHeldStreamUpstream(t, nil)
	h := newRoutedBodyReleaseHarness(t, nil, first.URL, second.URL)

	resp := h.post(t, routedTestBody(true, releaseTestContent))
	defer resp.Body.Close()
	br := readFirstEvent(t, resp)
	waitBudgetUsed(t, h, routedRetained(routedTestBody(true, releaseTestContent), releaseTestContent), "failover stream open")

	f, s := first.received(), second.received()
	if len(f) != 1 || len(s) != 1 {
		t.Fatalf("attempts: first=%d second=%d, want one each", len(f), len(s))
	}
	if !bytes.Contains(s[0], []byte(releaseTestContent)) || !bytes.Equal(f[0], s[0]) {
		t.Fatalf("failover attempt did not get the intact body: first=%d bytes second=%d bytes", len(f[0]), len(s[0]))
	}
	second.release()
	finishStream(t, br)
}

// A hedged pair sends the whole body to both legs; the body is given back
// once the winner is committed, while the loser may still be running.
func TestRoutedHedgedStreamSendsIntactBodyBeforeRelease(t *testing.T) {
	loser := newHeldStreamUpstream(t, nil)
	loser.holdOnly = true
	winner := newHeldStreamUpstream(t, nil)
	h := newRoutedBodyReleaseHarness(t, func(rb *config.RouterBackendConfig) { rb.HedgedRacingDelayMs = 20 }, loser.URL, winner.URL)

	resp := h.post(t, routedTestBody(true, releaseTestContent))
	defer resp.Body.Close()
	br := readFirstEvent(t, resp)
	waitBudgetUsed(t, h, routedRetained(routedTestBody(true, releaseTestContent), releaseTestContent), "hedged stream open")

	l, w := loser.received(), winner.received()
	if len(l) != 1 || len(w) != 1 {
		t.Fatalf("hedge legs: primary=%d secondary=%d, want one each", len(l), len(w))
	}
	if !bytes.Contains(w[0], []byte(releaseTestContent)) || !bytes.Equal(l[0], w[0]) {
		t.Fatalf("hedge legs did not both get the intact body: %d vs %d bytes", len(l[0]), len(w[0]))
	}
	winner.release()
	finishStream(t, br)
}

// ehbpReleaseHarness is a gateway in front of a fake TEE route. The TEE
// answers one token and holds the first stream open until releaseTEE.
type ehbpReleaseHarness struct {
	bodyReleaseHarness
	post       func(content string) *http.Response
	releaseTEE func()
	// promptSeen counts requests whose decrypted body carried the prompt
	// the test sent (want, set before post).
	promptSeen atomic.Int32
	want       atomic.Pointer[string]
}

func newEHBPReleaseHarness(t *testing.T, limits func(*config.Config), maxRequestBytes int64) *ehbpReleaseHarness {
	t.Helper()
	const teeModel = "deepseek-v4.1-flash-uncensored-tee"
	eh := &ehbpReleaseHarness{}
	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)
	gate := make(chan struct{})
	var gateOnce sync.Once
	eh.releaseTEE = func() { gateOnce.Do(func() { close(gate) }) }
	var hits atomic.Int32
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
		case "/v1/chat/completions":
			hit := hits.Add(1)
			plain, respCtx, err := teeIdentity.DecryptFullRequestBody(r, maxRequestBytes)
			if err != nil {
				ehbp.WriteProblemKeyConfig(w, "bad request")
				return
			}
			if want := eh.want.Load(); want != nil && bytes.Contains(plain, []byte(*want)) {
				eh.promptSeen.Add(1)
			}
			plain = nil
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			enc, err := teeIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				return
			}
			_, _ = enc.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
			enc.Flush()
			if hit == 1 {
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}
			_, _ = enc.Write([]byte("data: [DONE]\n\n"))
			_ = enc.Finish()
			w.Header().Set(ehbpUsagePromptHdr, "11")
			w.Header().Set(ehbpUsageCompletionHdr, "7")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		eh.releaseTEE()
		teeSrv.Close()
	})
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: teeModel, NormalizedModel: teeModel, Funding: "prepaid", Day: req.Day,
				BoundCredits: 500, PromptCacheHitRatePerMtok: 100,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 18})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coordSrv.Close)

	var srv *Server
	hnd, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: maxRequestBytes}
		limits(c)
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: teeSrv.URL, APIKey: "tee-secret", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{{
				ID: teeModel, UpstreamID: "deepseek-v4.1", MaxOutputTokens: 1024, ContextWindow: 65536,
				EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
			}},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_ehbp_release")
	gw := httptest.NewServer(hnd)
	t.Cleanup(gw.Close)
	eh.bodyReleaseHarness = bodyReleaseHarness{srv: srv, gw: gw, key: key}

	transport, err := ehbp.NewTransport(gw.URL, ehbp.WithKeysQuery("model="+teeModel))
	if err != nil {
		t.Fatal(err)
	}
	// A timeout turns a request the TEE holds by mistake into a failure
	// rather than a hang.
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
	eh.post = func(content string) *http.Response {
		t.Helper()
		eh.want.Store(&content)
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
			&dropReader{b: []byte(`{"model":"` + teeModel + `","stream":true,"messages":[{"role":"user","content":"` + content + `"}]}`)})
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ehbpModelHeader, teeModel)
		req.Header.Set(ehbpMaxTokensHeader, strconv.Itoa(512))
		req.Header.Set(malibuTrustHeader, "tee")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	return eh
}

// A model fallback after a failed routed model still sends the whole
// prompt: nothing is released (and so no frame forgets the body or the
// parsed prompt) until the second model's stream is committed.
func TestRoutedModelFallbackSendsIntactBodyBeforeRelease(t *testing.T) {
	first := newHeldStreamUpstream(t, func(int) int { return http.StatusBadGateway })
	second := newHeldStreamUpstream(t, nil)
	const fallbackModel = "deepseek/deepseek-v4.1-flash-fallback"
	h := newRoutedBodyReleaseHarness(t, func(rb *config.RouterBackendConfig) {
		m := rb.Models[0]
		m.ID, m.UpstreamID = fallbackModel, fallbackModel
		m.BaseURL = second.URL
		m.Upstreams = nil
		rb.Models = append(rb.Models, m)
	}, first.URL)

	body := `{"models":["` + routedTestModel + `","` + fallbackModel + `"],"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"` + releaseTestContent + `"}]}`
	resp := h.post(t, body)
	defer resp.Body.Close()
	br := readFirstEvent(t, resp)
	waitBudgetUsed(t, h, routedRetained(body, releaseTestContent), "fallback stream open")

	f, s := first.received(), second.received()
	if len(f) == 0 || len(s) != 1 {
		t.Fatalf("attempts: first model=%d second model=%d, want >=1 and 1", len(f), len(s))
	}
	if !bytes.Contains(s[0], []byte(releaseTestContent)) {
		t.Fatalf("fallback model did not get the intact prompt: %d bytes", len(s[0]))
	}
	second.release()
	finishStream(t, br)
}

// A first model that answers 200 and ends before any token is not a
// committed stream: the fallback model still gets the whole prompt. A
// release at the 200 header (before the first token) would send it none.
func TestRoutedModelFallbackAfterEmptyStreamSendsIntactBody(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(first.Close)
	second := newHeldStreamUpstream(t, nil)
	const fallbackModel = "deepseek/deepseek-v4.1-flash-fallback"
	h := newRoutedBodyReleaseHarness(t, func(rb *config.RouterBackendConfig) {
		m := rb.Models[0]
		m.ID, m.UpstreamID = fallbackModel, fallbackModel
		m.BaseURL = second.URL
		m.Upstreams = nil
		rb.Models = append(rb.Models, m)
	}, first.URL)
	body := `{"models":["` + routedTestModel + `","` + fallbackModel + `"],"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"` + releaseTestContent + `"}]}`
	resp := h.post(t, body)
	defer resp.Body.Close()
	br := readFirstEvent(t, resp)
	if s := second.received(); len(s) != 1 || !bytes.Contains(s[0], []byte(releaseTestContent)) {
		t.Fatalf("fallback model got %d requests without the intact prompt", len(s))
	}
	second.release()
	finishStream(t, br)
}

// A sealed (EHBP) TEE stream gives its body back once committed.
func TestEHBPTEEStreamReleasesRequestBodyBudgetWhileStreaming(t *testing.T) {
	eh := newEHBPReleaseHarness(t, ehbpReleaseLimits, 4<<20)

	a := eh.post(releaseTestContent)
	defer a.Body.Close()
	br := readFirstEvent(t, a)
	waitBudgetUsed(t, eh.bodyReleaseHarness, 0, "sealed stream open")

	b := eh.post(releaseTestContent)
	bBody, _ := io.ReadAll(b.Body)
	b.Body.Close()
	if b.StatusCode != http.StatusOK || !bytes.Contains(bBody, []byte("[DONE]")) {
		t.Fatalf("second sealed request while the first streams: status %d body %s", b.StatusCode, bBody)
	}
	if eh.promptSeen.Load() != 2 {
		t.Fatalf("TEE decrypted the intact prompt %d times, want 2", eh.promptSeen.Load())
	}
	eh.releaseTEE()
	finishStream(t, br)
	waitBudgetUsed(t, eh.bodyReleaseHarness, 0, "after both sealed requests")
}

// A sealed body is also charged to the sealed budget: with other sealed
// bytes in flight it is refused (503 gateway_busy) although the chat
// request-body budget has room, and it fits once they are gone. A committed
// sealed stream gives both back.
func TestEHBPSealedBodyBudgetBoundsSealedBytes(t *testing.T) {
	eh := newEHBPReleaseHarness(t, func(c *config.Config) {
		c.Limits.RequestBodyBytes = 2 << 20
		c.Limits.InflightRequestBodyBytes = 8 << 20
	}, 4<<20)
	eh.srv.sealedBodyBudget = newKeyedByteBudget(2 << 20)
	other := eh.srv.sealedBodyBudget.newHold("acct_other")
	if !other.acquire(1 << 20) {
		t.Fatal("setup: sealed budget refused 1 MiB")
	}

	refused := eh.post(releaseTestContent)
	rBody, _ := io.ReadAll(refused.Body)
	refused.Body.Close()
	if refused.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(rBody, []byte("gateway_busy")) {
		t.Fatalf("sealed request over the sealed budget: status %d body %s, want 503 gateway_busy", refused.StatusCode, rBody)
	}
	if eh.promptSeen.Load() != 0 {
		t.Fatal("a refused sealed request reached the TEE")
	}
	if used := eh.budgetUsed(); used != 0 {
		t.Fatalf("refused sealed request left %d bytes in the chat budget", used)
	}
	if used := eh.srv.sealedBodyBudget.used.Load(); used != 1<<20 {
		t.Fatalf("sealed budget holds %d bytes after the refusal, want the other hold's %d", used, 1<<20)
	}

	other.release()
	a := eh.post(releaseTestContent)
	defer a.Body.Close()
	br := readFirstEvent(t, a)
	waitBudgetUsed(t, eh.bodyReleaseHarness, 0, "sealed stream open")
	if used := eh.srv.sealedBodyBudget.used.Load(); used != 0 {
		t.Fatalf("committed sealed stream holds %d sealed budget bytes, want 0", used)
	}
	if eh.promptSeen.Load() != 1 {
		t.Fatalf("TEE decrypted the intact prompt %d times, want 1", eh.promptSeen.Load())
	}
	eh.releaseTEE()
	finishStream(t, br)
}

func TestGzipDecodeSlotCaps(t *testing.T) {
	s := &Server{}
	var releases []func()
	take := func(account string) bool {
		rel, ok := s.acquireGzipDecodeSlot(account)
		if ok {
			releases = append(releases, rel)
		}
		return ok
	}
	// Eight from one account fit (the former cap refused the third); the
	// ninth does not.
	for i := range 8 {
		if !take("acct_a") {
			t.Fatalf("gzip decode %d of one account refused", i+1)
		}
	}
	if take("acct_a") {
		t.Fatal("a ninth concurrent gzip decode from one account was admitted")
	}
	// Other accounts fill the process-wide cap of 32, then it holds.
	for _, acct := range []string{"acct_b", "acct_c", "acct_d"} {
		for i := range 8 {
			if !take(acct) {
				t.Fatalf("gzip decode %d of %s refused below the process cap", i+1, acct)
			}
		}
	}
	if take("acct_e") {
		t.Fatal("a 33rd concurrent gzip decode was admitted")
	}
	releases[0]()
	releases[0]() // idempotent
	if !take("acct_a") {
		t.Fatal("a released slot was not reusable")
	}
	if take("acct_e") {
		t.Fatal("double release freed two slots")
	}
	for _, rel := range releases {
		rel()
	}
	if s.gzipDecodeInFlight != 0 || len(s.gzipDecodeByAccount) != 0 {
		t.Fatalf("slots leaked: inflight=%d accounts=%v", s.gzipDecodeInFlight, s.gzipDecodeByAccount)
	}
}

// release may run from the committed stream and from the request's defer,
// even at once: the bytes go back exactly once.
func TestBudgetHoldReleaseIsIdempotentAndConcurrencySafe(t *testing.T) {
	b := newKeyedByteBudget(8 << 20)
	h := b.newHold("acct")
	if !h.acquire(3 << 20) {
		t.Fatal("acquire refused")
	}
	other := b.newHold("acct2")
	if !other.acquire(1 << 20) {
		t.Fatal("acquire refused")
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.release()
		}()
	}
	wg.Wait()
	h.release()
	if got := b.used.Load(); got != 1<<20 {
		t.Fatalf("budget used %d after releasing one hold, want %d", got, 1<<20)
	}
	if h.heldBytes() != 0 || b.byKey["acct"] != 0 {
		t.Fatalf("hold still charged: held=%d byKey=%d", h.heldBytes(), b.byKey["acct"])
	}
	other.release()
	if b.used.Load() != 0 || len(b.byKey) != 0 {
		t.Fatalf("budget not empty: used=%d byKey=%v", b.used.Load(), b.byKey)
	}
}

func TestRequestBodyReleaseRunsDropsOnceInReverse(t *testing.T) {
	ctx, rel := withRequestBodyRelease(context.Background())
	if requestBodyReleaseFrom(ctx) != rel {
		t.Fatal("release not found in context")
	}
	var order []int
	rel.onRelease(func() { order = append(order, 1) })
	rel.onRelease(func() { order = append(order, 2) })
	releaseRequestBody(ctx)
	releaseRequestBody(ctx)
	if len(order) != 2 || order[0] != 2 || order[1] != 1 {
		t.Fatalf("drops ran %v, want [2 1] once", order)
	}
	rel.onRelease(func() { order = append(order, 3) })
	if len(order) != 3 || order[2] != 3 {
		t.Fatalf("a drop registered after release did not run at once: %v", order)
	}
	// No release in the context: every call is a no-op.
	releaseRequestBody(context.Background())
	requestBodyReleaseFrom(context.Background()).onRelease(func() { t.Fatal("ran without a release") })
}

func TestRequestBodyBudgetDefaults(t *testing.T) {
	if got := imageBodyBudgetBytes(512 << 20); got != 64<<20 {
		t.Fatalf("image budget for 512 MiB = %d, want 64 MiB", got)
	}
	if got := imageBodyBudgetBytes(96 << 20); got != 32<<20 {
		t.Fatalf("image budget for 96 MiB = %d, want a third", got)
	}
	var srv *Server
	_, _, _, _ = newTestHarnessConfig(t, fakeOAuth{}, nil, func(s *Server) { srv = s })
	if srv.requestBodyBudget.limit != 512<<20 || srv.requestBodyBudget.perKey != 128<<20 {
		t.Fatalf("chat budget limit=%d perKey=%d, want 512 MiB / 128 MiB", srv.requestBodyBudget.limit, srv.requestBodyBudget.perKey)
	}
	if srv.imageBodyBudget.limit != 64<<20 {
		t.Fatalf("image budget limit=%d, want 64 MiB", srv.imageBodyBudget.limit)
	}
	// Sealed bodies stay bounded at the former 192 MiB default.
	if srv.sealedBodyBudget.limit != 192<<20 || srv.sealedBodyBudget.perKey != 48<<20 {
		t.Fatalf("sealed budget limit=%d perKey=%d, want 192 MiB / 48 MiB", srv.sealedBodyBudget.limit, srv.sealedBodyBudget.perKey)
	}
	if got := sealedBodyBudgetBytes(96 << 20); got != 96<<20 {
		t.Fatalf("sealed budget for 96 MiB = %d, want all of it", got)
	}
}

// A hedge leg the request-body budget keeps from being sent was never tried:
// its (healthy) upstream takes no failure or breaker strike for it.
func TestHedgeLegRefusedByBodyBudgetStrikesNoBreaker(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`+"\n\n")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(primary.Close)
	secondary := newHeldStreamUpstream(t, nil)
	h := newRoutedBodyReleaseHarness(t, func(rb *config.RouterBackendConfig) {
		rb.HedgedRacingDelayMs = 20
		m := &rb.Models[0]
		m.Upstreams = []config.RouterBackendUpstreamConfig{
			{BaseURL: primary.URL, APIKey: "k", UpstreamID: m.UpstreamID, EquivalentGroup: "g"},
			{BaseURL: secondary.URL, APIKey: "k", UpstreamID: m.UpstreamID + "-alt", EquivalentGroup: "g"},
		}
	}, primary.URL)
	body := routedTestBody(true, releaseTestContent)
	// Leave room for the request's own charges (~3 copies) but not a 4th.
	other := h.srv.requestBodyBudget.newHold("acct_filler")
	limit := h.srv.requestBodyBudget.limit
	n := int64(len(body))
	if !other.acquire(limit - 3*n - n/2) {
		t.Fatal("setup")
	}
	defer other.release()
	resp := h.post(t, body)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %.200s", resp.StatusCode, b)
	}
	if len(secondary.received()) != 0 || h.srv.requestBodyBudget.refused.Load() == 0 {
		t.Fatalf("the hedge leg was not refused by the budget (secondary hits %d, refusals %d)", len(secondary.received()), h.srv.requestBodyBudget.refused.Load())
	}
	h.srv.routerBackend.breakerMu.Lock()
	st := h.srv.routerBackend.breakers[secondary.URL]
	h.srv.routerBackend.breakerMu.Unlock()
	fails := 0
	if st != nil {
		fails = st.failures
	}
	if fails > 0 {
		t.Fatalf("healthy secondary got %d breaker strike(s) from a local budget refusal", fails)
	}
}
