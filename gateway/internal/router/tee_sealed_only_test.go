package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
)

// malibu-core#18: a -tee model is served only sealed (EHBP, RFC 9458) to
// its attested TEE route. Plaintext TEE serving was removed.

// assertEHBPRequired checks a plain request for a TEE-only model was refused
// with 400 ehbp_required before any upstream saw it.
func assertEHBPRequired(t *testing.T, what string, rec *httptest.ResponseRecorder, hits ...*atomic.Int64) {
	t.Helper()
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"`+errCodeEHBPRequired+`"`) {
		t.Fatalf("%s: status=%d body=%s, want 400 %s", what, rec.Code, rec.Body.String(), errCodeEHBPRequired)
	}
	if got := rec.Header().Get(malibuTEEHeader); got != "" {
		t.Fatalf("%s: refusal carries %s = %q", what, malibuTEEHeader, got)
	}
	for i, h := range hits {
		if n := h.Load(); n != 0 {
			t.Fatalf("%s: upstream %d was reached %d times", what, i, n)
		}
	}
}

// sealedOnlyOn turns on features.ehbp.tee_sealed_only (malibu-core#18).
func sealedOnlyOn(cfg *config.Config) { cfg.Features.EHBP.TEESealedOnly = true }

// With features.ehbp.tee_sealed_only off (the default) nothing is refused:
// behaviour is exactly what it was before malibu-core#18.
func TestTEESealedOnlyFlagOffChangesNothing(t *testing.T) {
	s := &Server{}
	if s.modelRequiresSealedTEE(context.Background(), "secure-tee") {
		t.Fatal("flag off must not refuse")
	}
	s.cfg.Features.EHBP.TEESealedOnly = true
	if !s.modelRequiresSealedTEE(context.Background(), "secure-tee") {
		t.Fatal("flag on must refuse a -tee slug")
	}
}

func TestIsTEESlug(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"secure-tee", true},
		{"vendor/model-v1-tee", true},
		{"SECURE-TEE", true},
		{"Secure-Tee", true},
		{"  secure-tee  ", true},
		{"secure-tee\n", true},
		{"-tee", true},
		{"secure", false},
		{"secure-tee-high", false},
		{"secure_tee", false},
		{"securetee", false},
		{"tee", false},
		{"secure-tee/x", false},
		{"", false},
		{"   ", false},
	} {
		if got := isTEESlug(tc.in); got != tc.want {
			t.Errorf("isTEESlug(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestModelConfigIsTEEOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.RouterBackendModelConfig
		want bool
	}{
		{"plain", config.RouterBackendModelConfig{ID: "m", UpstreamID: "m"}, false},
		{"id suffix", config.RouterBackendModelConfig{ID: "m-tee", UpstreamID: "m"}, true},
		{"id suffix upper case", config.RouterBackendModelConfig{ID: "M-TEE"}, true},
		{"id suffix with whitespace", config.RouterBackendModelConfig{ID: " m-tee "}, true},
		{"upstream_id suffix alone", config.RouterBackendModelConfig{ID: "m", UpstreamID: "vendor/m-TEE"}, false},
		{"upstream_id suffix on a tee-routed model", config.RouterBackendModelConfig{ID: "m", UpstreamID: "vendor/m-TEE", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example"}, true},
		{"alias suffix", config.RouterBackendModelConfig{ID: "m", UpstreamID: "m", Aliases: []string{"m-alt", "m-Tee"}}, true},
		{"alias without suffix", config.RouterBackendModelConfig{ID: "m", UpstreamID: "m", Aliases: []string{"m-alt", "tee-m"}}, false},
		{"tee routed, no suffix", config.RouterBackendModelConfig{ID: "vault", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example"}, true},
		{"ehbp enabled without url", config.RouterBackendModelConfig{ID: "vault", EHBPEnabled: true}, false},
		{"ehbp url without enabled", config.RouterBackendModelConfig{ID: "vault", EHBPUpstreamURL: "https://tee.example"}, false},
		{"suffix inside, not at end", config.RouterBackendModelConfig{ID: "m-tee-high", UpstreamID: "m-tee-v2"}, false},
	} {
		if got := modelConfigIsTEEOnly(tc.cfg); got != tc.want {
			t.Errorf("%s: modelConfigIsTEEOnly(%+v) = %v, want %v", tc.name, tc.cfg, got, tc.want)
		}
	}
}

// teeFailoverHarness is a -tee model whose TEE leg fails and whose second leg
// is a verified-equivalent non-TEE host: before malibu-core#18 a plain
// request could fail over to it.
func teeFailoverHarness(t *testing.T, acct string, zdrOther bool) (*fallbackBillingHarness, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var teeHits, otherHits atomic.Int64
	teeFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		teeHits.Add(1)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "down"})
	}))
	t.Cleanup(teeFail.Close)
	other := okUpstream(t, "leaked", &otherHits)
	fh := newFallbackBillingHarness(t, acct, func(cfg *config.Config) {
		cfg.Features.EHBP.Enabled = true
		cfg.Features.EHBP.TEESealedOnly = true
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "secure-tee", UpstreamID: "secure-tee", MaxOutputTokens: 1024, ContextWindow: 32768,
			EHBPEnabled: true, EHBPUpstreamURL: teeFail.URL,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: teeFail.URL},
				{BaseURL: other.URL, VerifiedEquivalent: ptrBool(true), ZDR: zdrOther},
			},
		}}
	})
	return fh, &teeHits, &otherHits
}

// TestPlaintextTEEOnlyRefusedFormerServingCases holds the tests that served
// a plain request on a TEE route or one of its failover legs. Plaintext TEE
// serving was removed for malibu-core#18, so each now checks only that the
// request is refused with 400 ehbp_required before any leg or billing hold.
// Each row is named after the test it replaces.
func TestPlaintextTEEOnlyRefusedFormerServingCases(t *testing.T) {
	type setup func(t *testing.T) (*fallbackBillingHarness, []*atomic.Int64)
	failover := func(zdrOther bool) setup {
		return func(t *testing.T) (*fallbackBillingHarness, []*atomic.Int64) {
			fh, tee, other := teeFailoverHarness(t, "acct-plain-tee-folded", zdrOther)
			return fh, []*atomic.Int64{tee, other}
		}
	}
	trust := func(t *testing.T) (*fallbackBillingHarness, []*atomic.Int64) {
		fh, tee, other, base := trustTEEHarness(t, true, sealedOnlyOn)
		return fh, []*atomic.Int64{tee, other, base}
	}
	const secureTEE = `{"model":"secure-tee","messages":[{"role":"user","content":"secret"}]}`
	const secureBase = `{"model":"secure","messages":[{"role":"user","content":"secret"}]}`
	for _, tc := range []struct {
		name  string
		setup setup
		body  string
		hdr   map[string]string
	}{
		{"TestMalibuTEEHeaderAbsentAfterFailoverToNonTEELeg", failover(false), secureTEE, nil},
		{"TestMalibuTEEHeaderOnStreamingTEERoute", failover(false), `{"model":"secure-tee","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil},
		{"TestMalibuSortPrivacyNeverUsesNonTEELegs/privacy", failover(false), secureTEE, map[string]string{malibuSortHeader: "privacy"}},
		{"TestMalibuSortPrivacyNeverUsesNonTEELegs/no_header", failover(false), secureTEE, nil},
		{"TestMalibuTrustTEENeverFailsOverToNonTEELeg/trust_tee", failover(true), secureTEE, map[string]string{malibuTrustHeader: "tee"}},
		{"TestMalibuTrustTEENeverFailsOverToNonTEELeg/no_header", failover(true), secureTEE, nil},
		{"TestMalibuTrustZDRAcceptsTEERoute", trust, secureBase, map[string]string{malibuTrustHeader: "zdr"}},
		{"TestMalibuTrustTEEWithSortPrivacyResolvesBaseModel", trust, secureBase, map[string]string{malibuTrustHeader: "tee", malibuSortHeader: "privacy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fh, hits := tc.setup(t)
			rec := fh.send(t, tc.body, tc.hdr)
			assertEHBPRequired(t, tc.name, rec, hits...)
			if admitted, _ := fh.snapshot(); len(admitted) != 0 {
				t.Fatalf("billing admitted %v for a refused plain request", admitted)
			}
		})
	}
}

// Every way a plain request can name a TEE-only model is refused before any
// upstream: the slug, a TEE-routed id without the suffix, a -tee alias, an
// upstream_id ending in -tee, and a reasoning alias of any of them.
func TestPlainRequestForTEEOnlyModelRefused(t *testing.T) {
	var teeHits, plainHits atomic.Int64
	tee := okUpstream(t, "from-tee", &teeHits)
	plain := okUpstream(t, "from-plain", &plainHits)
	fh := newFallbackBillingHarness(t, "acct-plain-tee-only", func(cfg *config.Config) {
		cfg.Features.EHBP.Enabled = true
		cfg.Features.EHBP.TEESealedOnly = true
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.Features.ResponsesAPIEnabled = true
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID: "secure-tee", UpstreamID: "secure", MaxOutputTokens: 1024, ContextWindow: 32768,
				EHBPEnabled: true, EHBPUpstreamURL: tee.URL, BaseURL: tee.URL,
				Reasoning: true, SupportedReasoningEfforts: []string{"high"},
			},
			{
				ID: "vault", UpstreamID: "vault", MaxOutputTokens: 1024, ContextWindow: 32768,
				EHBPEnabled: true, EHBPUpstreamURL: tee.URL, BaseURL: tee.URL,
				Reasoning: true, SupportedReasoningEfforts: []string{"high"},
			},
			{
				ID: "aliased", UpstreamID: "aliased", Aliases: []string{"aliased-tee"},
				MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: plain.URL,
			},
			{
				ID: "upstreamed", UpstreamID: "vendor/Upstreamed-TEE",
				MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: plain.URL,
			},
			{ID: "plain-only", UpstreamID: "plain-only", MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: plain.URL},
		}
	})
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+fh.key)
		req.Header.Set("Content-Type", "application/json")
		if path == "/v1/messages" {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
		rec := httptest.NewRecorder()
		fh.h.ServeHTTP(rec, req)
		return rec
	}
	chat := func(model string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"secret"}]}`
	}
	for _, tc := range []struct {
		name, path, body string
	}{
		{"chat -tee slug", "/v1/chat/completions", chat("secure-tee")},
		{"responses -tee slug", "/v1/responses", `{"model":"secure-tee","input":"secret"}`},
		{"messages -tee slug", "/v1/messages", `{"model":"secure-tee","max_tokens":16,"messages":[{"role":"user","content":"secret"}]}`},
		{"upper case slug", "/v1/chat/completions", chat("SECURE-TEE")},
		{"unknown -tee slug", "/v1/chat/completions", chat("ghost-tee")},
		{"tee-routed without suffix", "/v1/chat/completions", chat("vault")},
		{"tee-routed without suffix on responses", "/v1/responses", `{"model":"vault","input":"secret"}`},
		{"model whose alias is -tee, by id", "/v1/chat/completions", chat("aliased")},
		{"model whose alias is -tee, by alias", "/v1/chat/completions", chat("aliased-tee")},
		{"reasoning alias of -tee slug", "/v1/chat/completions", chat("secure-tee-high")},
		{"reasoning alias of tee-routed model", "/v1/chat/completions", chat("vault-high")},
		{"model array with -tee first", "/v1/chat/completions", `{"models":["secure-tee","plain-only"],"messages":[{"role":"user","content":"secret"}]}`},
		{"model array on messages", "/v1/messages", `{"models":["vault","plain-only"],"max_tokens":16,"messages":[{"role":"user","content":"secret"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(tc.path, tc.body)
			assertEHBPRequired(t, tc.name, rec, &teeHits, &plainHits)
			if tc.path == "/v1/messages" && !strings.Contains(rec.Body.String(), `"type":"error"`) {
				t.Fatalf("/v1/messages refusal must be Anthropic-shaped: %s", rec.Body.String())
			}
		})
	}
	if admitted, _ := fh.snapshot(); len(admitted) != 0 {
		t.Fatalf("billing admitted %v for refused plain requests", admitted)
	}
	// Control: a model that is not TEE-only is still served in plain.
	rec := post("/v1/chat/completions", chat("plain-only"))
	if rec.Code != http.StatusOK || plainHits.Load() != 1 || teeHits.Load() != 0 {
		t.Fatalf("plain-only: status=%d plain=%d tee=%d body=%s", rec.Code, plainHits.Load(), teeHits.Load(), rec.Body.String())
	}
	// upstream_id is the backend's name, not a buyer-facing one: a plain
	// route whose upstream_id ends in -TEE is still served in plain.
	rec = post("/v1/chat/completions", chat("upstreamed"))
	if rec.Code != http.StatusOK || plainHits.Load() != 2 || teeHits.Load() != 0 {
		t.Fatalf("upstreamed: status=%d plain=%d tee=%d body=%s", rec.Code, plainHits.Load(), teeHits.Load(), rec.Body.String())
	}
}

// sealedTEEHarness runs the gateway with a TEE route ("secure-tee") whose
// stub enclave speaks EHBP, a coordinator stub that hands out provider keys
// (so a client can seal a request for a model that is not TEE-routed), and
// a plain -tee model that is not TEE-routed ("orphan-tee").
type sealedTEEHarness struct {
	srv       *Server
	gw        *httptest.Server
	apiKey    string
	coordChat atomic.Int64
	// coordControl counts the non-TEE fleet control requests.
	coordControl atomic.Int64
	teeChat      atomic.Int64
	plainHits    atomic.Int64

	mu sync.Mutex
	// teeRespHeaders are set on the stub enclave's chat response.
	teeRespHeaders map[string]string
	// evidence maps a digest path segment to the stub's answer.
	evidence     map[string]stubEvidence
	evidenceAuth []string
}

type stubEvidence struct {
	status int
	body   []byte
}

const (
	sealedTEEPrompt       = "SEALED-TEE-PROMPT"
	sealedTEEReply        = "SEALED-TEE-REPLY"
	sealedTEEInboundToken = "tee-inbound-secret"
)

func newSealedTEEHarness(t *testing.T, ehbpEnabled bool) *sealedTEEHarness {
	t.Helper()
	sh := &sealedTEEHarness{evidence: map[string]stubEvidence{}}
	coordIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	coordConfig, err := coordIdentity.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	coordFP := ehbp.ConfigFingerprint(coordConfig)
	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)

	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
		case r.URL.Path == "/v1/chat/completions":
			sh.teeChat.Add(1)
			plainReq, respCtx, err := teeIdentity.DecryptFullRequestBody(r, 1<<20)
			if err != nil {
				ehbp.WriteProblemKeyConfig(w, err.Error())
				return
			}
			if !bytes.Contains(plainReq, []byte(sealedTEEPrompt)) {
				http.Error(w, "missing prompt", http.StatusBadRequest)
				return
			}
			encWriter, err := teeIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			sh.mu.Lock()
			for k, v := range sh.teeRespHeaders {
				w.Header().Set(k, v)
			}
			sh.mu.Unlock()
			_, _ = encWriter.Write([]byte(`{"id":"tee-1","choices":[{"message":{"content":"` + sealedTEEReply + `"}}]}`))
			_ = encWriter.Finish()
		case strings.HasPrefix(r.URL.Path, upstreamEvidencePathPrefix):
			sh.mu.Lock()
			sh.evidenceAuth = append(sh.evidenceAuth, r.Header.Get("Authorization"))
			ev, ok := sh.evidence[strings.TrimPrefix(r.URL.Path, upstreamEvidencePathPrefix)]
			sh.mu.Unlock()
			if !ok || ev.status == http.StatusNotFound {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(ev.status)
			_, _ = w.Write(ev.body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(teeSrv.Close)
	plainUp := okUpstream(t, "plain", &sh.plainHits)

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/ehbp/keys":
			writeJSON(w, http.StatusOK, ehbpKeyJSONPayload{
				KeyID:        coordFP,
				ConfigBase64: base64.StdEncoding.EncodeToString(coordConfig),
				ModelID:      r.URL.Query().Get("model"),
				Boundary:     "provider",
			})
		case routedBillingAdmitPath:
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_sealed", AccountID: "acct-sealed-tee", RequestID: "r1",
				Model: "secure-tee", NormalizedModel: "secure-tee",
				Funding: "prepaid", Day: "2026-12-07", BoundCredits: 500,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 1})
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			if r.Header.Get("Ehbp-Encapsulated-Key") == "" && bytes.Contains(raw, []byte(`"model":"fleet-control"`)) {
				sh.coordControl.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, seamCompletionJSON)
				return
			}
			sh.coordChat.Add(1)
			http.Error(w, "coordinator must not see a -tee request", http.StatusInternalServerError)
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coordSrv.Close)

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Quotas.IdlessDedupeWindowSeconds = 60
		c.Features.EHBP = config.EHBPConfig{Enabled: ehbpEnabled, MaxRequestBytes: 4 << 20, TEESealedOnly: ehbpEnabled}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:             true,
			TimeoutSeconds:      10,
			MaxConcurrency:      4,
			PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{
				{
					ID: "secure-tee", UpstreamID: "secure", MaxOutputTokens: 1024, ContextWindow: 65536,
					EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL, EHBPInboundToken: sealedTEEInboundToken,
				},
				{
					ID: "orphan-tee", UpstreamID: "orphan", MaxOutputTokens: 1024, ContextWindow: 65536,
					BaseURL: plainUp.URL,
				},
				{
					ID: "plain-only", UpstreamID: "plain-only", MaxOutputTokens: 1024, ContextWindow: 65536,
					BaseURL: plainUp.URL,
				},
			},
		}
	}, func(s *Server) { sh.srv = s })
	sh.apiKey = createAccountAndKey(t, store, cfg, "acct-sealed-tee")
	sh.gw = httptest.NewServer(h)
	t.Cleanup(sh.gw.Close)
	return sh
}

func (sh *sealedTEEHarness) setTEERespHeaders(h map[string]string) {
	sh.mu.Lock()
	sh.teeRespHeaders = h
	sh.mu.Unlock()
}

// sealedChat sends a sealed chat request for model, with keys discovered for
// keysModel.
func (sh *sealedTEEHarness) sealedChat(t *testing.T, keysModel, model string) (*http.Response, []byte) {
	t.Helper()
	tr, err := ehbp.NewTransport(sh.gw.URL, ehbp.WithKeysQuery("model="+keysModel))
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, sh.gw.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"`+sealedTEEPrompt+`"}]}`))
	req.Header.Set("Authorization", "Bearer "+sh.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ehbpModelHeader, model)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatalf("sealed %s: %v", model, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, body
}

func (sh *sealedTEEHarness) plainChat(t *testing.T, model string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, sh.gw.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+sh.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("plain %s: %v", model, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, body
}

func (sh *sealedTEEHarness) getEvidence(t *testing.T, digest string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, sh.gw.URL+upstreamEvidencePathPrefix+digest, nil)
	req.Header.Set("Authorization", "Bearer "+sh.apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET evidence: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, body
}

func (sh *sealedTEEHarness) idlessEntries() int {
	sh.srv.idlessDedupe.mu.Lock()
	defer sh.srv.idlessDedupe.mu.Unlock()
	return len(sh.srv.idlessDedupe.entries)
}

func evidenceDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// A sealed request for a -tee name with no TEE route is refused with 503
// tee_route_unavailable and never reaches the coordinator or a plain leg.
func TestSealedTEESlugWithoutTEERouteUnavailable(t *testing.T) {
	sh := newSealedTEEHarness(t, true)
	for _, model := range []string{"orphan-tee", "ghost-tee"} {
		// Keys come from a non-TEE model: discovery for the -tee name itself is refused (below).
		resp, body := sh.sealedChat(t, "fleet-control", model)
		if resp.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(body, []byte(`"code":"`+errCodeTEERouteAbsent+`"`)) {
			t.Fatalf("%s: status=%d body=%s, want 503 %s", model, resp.StatusCode, body, errCodeTEERouteAbsent)
		}
		if got := resp.Header.Get(malibuTEEHeader); got != "" {
			t.Fatalf("%s: refusal carries %s = %q", model, malibuTEEHeader, got)
		}
	}
	// Key discovery for such a name never returns coordinator (provider) keys.
	for _, model := range []string{"orphan-tee", "ghost-tee"} {
		for _, path := range []string{"/v1/ehbp/keys?model=" + model, "/.well-known/hpke-keys?model=" + model} {
			resp, err := http.Get(sh.gw.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(b, []byte(errCodeTEERouteAbsent)) {
				t.Fatalf("%s: status=%d body=%s, want 503 %s", path, resp.StatusCode, b, errCodeTEERouteAbsent)
			}
		}
	}
	if sh.coordChat.Load() != 0 || sh.plainHits.Load() != 0 || sh.teeChat.Load() != 0 {
		t.Fatalf("sealed -tee request reached an upstream: coord=%d plain=%d tee=%d", sh.coordChat.Load(), sh.plainHits.Load(), sh.teeChat.Load())
	}
}

func TestSealedTEEUpstreamAttestationHeader(t *testing.T) {
	sh := newSealedTEEHarness(t, true)
	good := evidenceDigest([]byte(`{"evidence":"ok"}`))
	const attested = "v=1; ehbp=rfc9458; attestation=client-verify; upstream=gpu-tee-attested"
	for _, tc := range []struct {
		name         string
		hdr          map[string]string
		wantTEE      string
		wantEvidence string
	}{
		{"attested with valid digest", map[string]string{teeRouterUpstreamAttestationHeader: "gpu-tee-attested", teeRouterUpstreamEvidenceHeader: good}, attested, good},
		{"no upstream headers", nil, wantTEESealed, ""},
		{"evidence header missing", map[string]string{teeRouterUpstreamAttestationHeader: "gpu-tee-attested"}, wantTEESealed, ""},
		{"attestation header missing", map[string]string{teeRouterUpstreamEvidenceHeader: good}, wantTEESealed, ""},
		{"attestation value wrong", map[string]string{teeRouterUpstreamAttestationHeader: "tls-unmeasured", teeRouterUpstreamEvidenceHeader: good}, wantTEESealed, ""},
		{"digest too short", map[string]string{teeRouterUpstreamAttestationHeader: "gpu-tee-attested", teeRouterUpstreamEvidenceHeader: "sha256:abcd"}, wantTEESealed, ""},
		{"digest upper case", map[string]string{teeRouterUpstreamAttestationHeader: "gpu-tee-attested", teeRouterUpstreamEvidenceHeader: strings.ToUpper(good)}, wantTEESealed, ""},
		{"digest wrong algorithm", map[string]string{teeRouterUpstreamAttestationHeader: "gpu-tee-attested", teeRouterUpstreamEvidenceHeader: "sha512:" + strings.TrimPrefix(good, "sha256:")}, wantTEESealed, ""},
		{"digest not hex", map[string]string{teeRouterUpstreamAttestationHeader: "gpu-tee-attested", teeRouterUpstreamEvidenceHeader: "sha256:" + strings.Repeat("z", 64)}, wantTEESealed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh.setTEERespHeaders(tc.hdr)
			resp, body := sh.sealedChat(t, "secure-tee", "secure-tee")
			if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(sealedTEEReply)) {
				t.Fatalf("status=%d body=%s", resp.StatusCode, body)
			}
			if got := resp.Header.Values(malibuTEEHeader); len(got) != 1 || got[0] != tc.wantTEE {
				t.Fatalf("%s = %v, want %q", malibuTEEHeader, got, tc.wantTEE)
			}
			if got := resp.Header.Get(teeRouterUpstreamEvidenceHeader); got != tc.wantEvidence {
				t.Fatalf("%s = %q, want %q", teeRouterUpstreamEvidenceHeader, got, tc.wantEvidence)
			}
			if got := resp.Header.Get(teeRouterUpstreamAttestationHeader); got != "" {
				t.Fatalf("tee-router's %s leaked to the buyer: %q", teeRouterUpstreamAttestationHeader, got)
			}
		})
	}
	if sh.coordChat.Load() != 0 || sh.plainHits.Load() != 0 {
		t.Fatalf("sealed TEE request left the TEE route: coord=%d plain=%d", sh.coordChat.Load(), sh.plainHits.Load())
	}
}

func TestMalibuTEEHeaderValueForUpstreamAttested(t *testing.T) {
	for _, tc := range []struct {
		sealed, attested bool
		want             string
	}{
		{true, true, "v=1; ehbp=rfc9458; attestation=client-verify; upstream=gpu-tee-attested"},
		{true, false, wantTEESealed},
		// upstreamAttested counts only for a sealed response.
		{false, true, wantTEEPlain},
		{false, false, wantTEEPlain},
	} {
		if got := malibuTEEHeaderValueFor(tc.sealed, tc.attested); got != tc.want {
			t.Errorf("malibuTEEHeaderValueFor(%v, %v) = %q, want %q", tc.sealed, tc.attested, got, tc.want)
		}
	}
}

func TestUpstreamEvidenceEndpoint(t *testing.T) {
	sh := newSealedTEEHarness(t, true)
	bundle := []byte(`{"cpu_quote":"AAAA","gpu":{"nonce":"n1"},"note":"exact bytes é"}` + "\n")
	good := evidenceDigest(bundle)
	gone := evidenceDigest([]byte(`{"gone":true}`))
	lying := evidenceDigest([]byte(`{"claimed":true}`))
	sh.mu.Lock()
	sh.evidence[good] = stubEvidence{status: http.StatusOK, body: bundle}
	sh.evidence[gone] = stubEvidence{status: http.StatusNotFound}
	sh.evidence[lying] = stubEvidence{status: http.StatusOK, body: []byte(`{"claimed":false}`)}
	sh.mu.Unlock()

	t.Run("bad digest", func(t *testing.T) {
		for _, d := range []string{
			"", "abc", "sha256:abcd", strings.ToUpper(good), "sha512:" + strings.TrimPrefix(good, "sha256:"),
			"sha256:" + strings.Repeat("z", 64), good + "00",
		} {
			resp, body := sh.getEvidence(t, d)
			if resp.StatusCode != http.StatusBadRequest || !bytes.Contains(body, []byte("invalid_evidence_digest")) {
				t.Fatalf("digest %q: status=%d body=%s, want 400 invalid_evidence_digest", d, resp.StatusCode, body)
			}
		}
	})
	t.Run("not found upstream", func(t *testing.T) {
		resp, body := sh.getEvidence(t, gone)
		if resp.StatusCode != http.StatusNotFound || !bytes.Contains(body, []byte(`"code":"upstream_evidence_not_found"`)) {
			t.Fatalf("status=%d body=%s, want 404 upstream_evidence_not_found", resp.StatusCode, body)
		}
	})
	t.Run("relayed byte for byte", func(t *testing.T) {
		resp, body := sh.getEvidence(t, good)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, bundle) {
			t.Fatalf("status=%d body=%q, want %q", resp.StatusCode, body, bundle)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q", ct)
		}
	})
	t.Run("body does not hash to digest", func(t *testing.T) {
		resp, body := sh.getEvidence(t, lying)
		if resp.StatusCode != http.StatusBadGateway || bytes.Contains(body, []byte(`"claimed":false`)) {
			t.Fatalf("status=%d body=%s, want 502 without the upstream body", resp.StatusCode, body)
		}
	})
	t.Run("inbound token sent as bearer", func(t *testing.T) {
		sh.mu.Lock()
		auths := append([]string(nil), sh.evidenceAuth...)
		sh.mu.Unlock()
		if len(auths) != 3 {
			t.Fatalf("tee-router saw %d evidence requests, want 3 (bad digests never forwarded)", len(auths))
		}
		for _, a := range auths {
			if a != "Bearer "+sealedTEEInboundToken {
				t.Fatalf("Authorization = %q, want the model's EHBPInboundToken as a Bearer token", a)
			}
		}
	})
}

func TestUpstreamEvidenceEndpointNeedsAPIKey(t *testing.T) {
	sh := newSealedTEEHarness(t, true)
	good := evidenceDigest([]byte(`{}`))
	sh.mu.Lock()
	sh.evidence[good] = stubEvidence{status: http.StatusOK, body: []byte(`{}`)}
	sh.mu.Unlock()
	for _, auth := range []string{"", "Bearer not-a-key"} {
		req, _ := http.NewRequest(http.MethodGet, sh.gw.URL+upstreamEvidencePathPrefix+good, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q: status=%d, want 401", auth, resp.StatusCode)
		}
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if len(sh.evidenceAuth) != 0 {
		t.Fatal("tee-router was asked for evidence without an API key")
	}
}

func TestUpstreamEvidenceEndpointEHBPDisabled(t *testing.T) {
	sh := newSealedTEEHarness(t, false)
	good := evidenceDigest([]byte(`{}`))
	sh.mu.Lock()
	sh.evidence[good] = stubEvidence{status: http.StatusOK, body: []byte(`{}`)}
	sh.mu.Unlock()
	resp, body := sh.getEvidence(t, good)
	if resp.StatusCode != http.StatusNotFound || !bytes.Contains(body, []byte("ehbp_disabled")) {
		t.Fatalf("status=%d body=%s, want 404 ehbp_disabled", resp.StatusCode, body)
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if len(sh.evidenceAuth) != 0 {
		t.Fatalf("tee-router was asked for evidence with EHBP disabled")
	}
}

// Id-less dedupe never sees a TEE request: neither a sealed TEE request nor a
// refused plain -tee request claims a slot in the index.
func TestIdlessDedupeNeverSeesTEERequests(t *testing.T) {
	sh := newSealedTEEHarness(t, true)
	if sh.srv == nil || sh.srv.idlessDedupeWindow() <= 0 {
		t.Fatal("harness must run with id-less dedupe enabled")
	}
	resp, body := sh.sealedChat(t, "secure-tee", "secure-tee")
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(sealedTEEReply)) {
		t.Fatalf("sealed: status=%d body=%s", resp.StatusCode, body)
	}
	if n := sh.idlessEntries(); n != 0 {
		t.Fatalf("sealed TEE request left %d id-less dedupe entries", n)
	}
	for _, model := range []string{"secure-tee", "orphan-tee"} {
		resp, body = sh.plainChat(t, model)
		if resp.StatusCode != http.StatusBadRequest || !bytes.Contains(body, []byte(errCodeEHBPRequired)) {
			t.Fatalf("plain %s: status=%d body=%s", model, resp.StatusCode, body)
		}
		if n := sh.idlessEntries(); n != 0 {
			t.Fatalf("refused plain %s left %d id-less dedupe entries", model, n)
		}
	}
	if sh.plainHits.Load() != 0 || sh.coordChat.Load() != 0 {
		t.Fatalf("plain -tee request reached an upstream: plain=%d coord=%d", sh.plainHits.Load(), sh.coordChat.Load())
	}
	// Control: an id-less plain request for a fleet model does claim a slot,
	// so the empty index above is not an artefact of the harness.
	resp, body = sh.plainChat(t, "fleet-control")
	if resp.StatusCode != http.StatusOK || sh.coordControl.Load() != 1 {
		t.Fatalf("fleet-control: status=%d coord=%d body=%s", resp.StatusCode, sh.coordControl.Load(), body)
	}
	if n := sh.idlessEntries(); n != 1 {
		t.Fatalf("fleet-control left %d id-less dedupe entries, want 1", n)
	}
}

// A relay-blind envelope for a -tee model is refused before the provider
// fleet is reached: it would bypass the TEE route.
func TestRelayBlindEnvelopeForTEEModelRefused(t *testing.T) {
	dispatchCalls := 0
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Features.RelayBlindRequests.Enabled = true
		cfg.Features.EHBP.Enabled = true
		cfg.Features.EHBP.TEESealedOnly = true
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dispatchCalls++
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}))
	fullKey := createAccountAndKey(t, store, cfg, "acct_relay_blind_tee")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(validRelayBlindRequestEnvelope(t, map[string]any{"model": "secure-tee"})))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	assertErrorCode(t, resp.Body.String(), errCodeEHBPRequired)
	if dispatchCalls != 0 {
		t.Fatalf("dispatch calls=%d", dispatchCalls)
	}
	if got := countAuditEvents(t, dbPath, "relay_blind_required_rejected"); got != 1 {
		t.Fatalf("audit rows=%d want 1", got)
	}
	if payload := relayBlindAuditPayload(t, dbPath, "relay_blind_required_rejected"); !strings.Contains(payload, `"reason_code":"`+errCodeEHBPRequired+`"`) {
		t.Fatalf("audit payload %s", payload)
	}
}

// The facade-disabled relay-blind entry (/v1/responses with the Responses
// API off) refuses a -tee model and writes the audit row too.
func TestRelayBlindDisabledEndpointRefusesTEEModel(t *testing.T) {
	dispatchCalls := 0
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Features.RelayBlindRequests.Enabled = true
		cfg.Features.ResponsesAPIEnabled = false
		cfg.Features.EHBP.Enabled = true
		cfg.Features.EHBP.TEESealedOnly = true
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dispatchCalls++
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}))
	fullKey := createAccountAndKey(t, store, cfg, "acct_relay_blind_tee_responses")
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(validRelayBlindRequestEnvelope(t, map[string]any{"model": "secure-tee", "endpoint_family": "responses"})))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	assertErrorCode(t, resp.Body.String(), errCodeEHBPRequired)
	if dispatchCalls != 0 {
		t.Fatalf("dispatch calls=%d", dispatchCalls)
	}
	if got := countAuditEvents(t, dbPath, "relay_blind_required_rejected"); got != 1 {
		t.Fatalf("audit rows=%d want 1", got)
	}
}

func TestModelsEHBPRequiredCapability(t *testing.T) {
	fetchModels := func(t *testing.T, ehbpEnabled, teeSealedOnly bool) map[string]map[string]any {
		t.Helper()
		coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				writeJSON(w, http.StatusOK, map[string]any{
					"object": "list",
					"data": []any{
						map[string]any{
							"id":       "coord-nocaps-tee",
							"object":   "model",
							"owned_by": "malibu",
						},
						map[string]any{
							"id":       "coord-spoofed",
							"object":   "model",
							"owned_by": "malibu",
							"capabilities": map[string]any{
								"tools":           true,
								"reasoning":       false,
								"response_format": true,
								"vision":          false,
								"context_length":  32768,
								"tool_choice":     []string{"auto", "none"},
								"ehbp":            true,
								"ehbp_required":   true,
							},
						},
						map[string]any{
							"id":       "coord-caps-tee",
							"object":   "model",
							"owned_by": "malibu",
							"capabilities": map[string]any{
								"tools":           false,
								"reasoning":       false,
								"response_format": false,
								"vision":          false,
								"context_length":  16384,
								"tool_choice":     []string{},
								"ehbp":            true,
								"ehbp_required":   true,
							},
						},
					},
				})
			default:
				writeJSON(w, http.StatusOK, map[string]any{})
			}
		}))
		t.Cleanup(coordSrv.Close)

		teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{})
		}))
		t.Cleanup(teeSrv.Close)

		h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
			c.Coordinator.BuyerURL = coordSrv.URL
			c.Coordinator.OperatorURL = coordSrv.URL
			c.Features.EHBP = config.EHBPConfig{
				Enabled:         ehbpEnabled,
				TEESealedOnly:   teeSealedOnly,
				MaxRequestBytes: 4 << 20,
			}
			c.RouterBackend = config.RouterBackendConfig{
				Enabled:             true,
				TimeoutSeconds:      10,
				MaxConcurrency:      4,
				PerModelConcurrency: 2,
				Models: []config.RouterBackendModelConfig{
					{
						ID: "secure-tee", UpstreamID: "secure", MaxOutputTokens: 1024, ContextWindow: 65536,
						EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
					},
					{
						ID: "deepseek-v4.1-flash-1214-uncensored-tee", UpstreamID: "deepseek-v4.1", MaxOutputTokens: 1024, ContextWindow: 65536,
						EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
					},
					{
						ID: "vault", UpstreamID: "vault", MaxOutputTokens: 1024, ContextWindow: 32768,
						EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
					},
					{
						ID: "aliased", UpstreamID: "aliased", Aliases: []string{"aliased-tee"},
						MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: teeSrv.URL,
					},
					{
						ID: "upstreamed", UpstreamID: "vendor/Upstreamed-TEE",
						MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: teeSrv.URL,
					},
					{
						ID: "plain-only", UpstreamID: "plain-only",
						MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: teeSrv.URL,
					},
				},
			}
		})
		apiKey := createAccountAndKey(t, store, cfg, "acct-models-ehbp-req")
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/models status=%d body=%s", rec.Code, rec.Body.String())
		}
		var parsed struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("decode /v1/models: %v", err)
		}
		byID := make(map[string]map[string]any, len(parsed.Data))
		for _, entry := range parsed.Data {
			if id, _ := entry["id"].(string); id != "" {
				byID[id] = entry
			}
		}
		return byID
	}

	assertCaps := func(t *testing.T, byID map[string]map[string]any, id string, wantEHBP, wantEHBPRequired bool) {
		t.Helper()
		entry, ok := byID[id]
		if !ok {
			t.Fatalf("model %q missing from /v1/models (must not be hidden)", id)
		}
		caps, _ := entry["capabilities"].(map[string]any)
		gotEHBP, hasEHBP := caps["ehbp"]
		if wantEHBP {
			if !hasEHBP || gotEHBP != true {
				t.Fatalf("%s: capabilities.ehbp=%v (present=%v), want true", id, gotEHBP, hasEHBP)
			}
		} else if hasEHBP {
			t.Fatalf("%s: capabilities.ehbp=%v, want absent", id, gotEHBP)
		}
		gotReq, hasReq := caps["ehbp_required"]
		if wantEHBPRequired {
			if !hasReq || gotReq != true {
				t.Fatalf("%s: capabilities.ehbp_required=%v (present=%v), want true", id, gotReq, hasReq)
			}
		} else if hasReq {
			t.Fatalf("%s: capabilities.ehbp_required=%v, want absent", id, gotReq)
		}
	}

	t.Run("ehbp on and tee_sealed_only on", func(t *testing.T) {
		byID := fetchModels(t, true, true)
		assertCaps(t, byID, "secure-tee", true, true)
		assertCaps(t, byID, "deepseek-v4.1-flash-1214-uncensored-tee", true, true)
		assertCaps(t, byID, "vault", true, true)
		assertCaps(t, byID, "aliased", false, true)
		assertCaps(t, byID, "coord-nocaps-tee", false, true)
		assertCaps(t, byID, "coord-caps-tee", true, true)
		assertCaps(t, byID, "coord-spoofed", true, false)
		assertCaps(t, byID, "upstreamed", false, false)
		assertCaps(t, byID, "plain-only", false, false)
	})

	t.Run("ehbp on and tee_sealed_only off", func(t *testing.T) {
		byID := fetchModels(t, true, false)
		assertCaps(t, byID, "secure-tee", true, false)
		assertCaps(t, byID, "deepseek-v4.1-flash-1214-uncensored-tee", true, true)
		assertCaps(t, byID, "vault", true, false)
		assertCaps(t, byID, "aliased", false, false)
		assertCaps(t, byID, "coord-nocaps-tee", false, false)
		if _, hasCaps := byID["coord-nocaps-tee"]["capabilities"]; hasCaps {
			t.Fatalf("coord-nocaps-tee should not gain capabilities map when tee_sealed_only is off: %+v", byID["coord-nocaps-tee"])
		}
		assertCaps(t, byID, "coord-caps-tee", true, false)
		assertCaps(t, byID, "coord-spoofed", true, false)
		assertCaps(t, byID, "upstreamed", false, false)
		assertCaps(t, byID, "plain-only", false, false)
	})

	t.Run("ehbp off and tee_sealed_only on", func(t *testing.T) {
		byID := fetchModels(t, false, true)
		assertCaps(t, byID, "secure-tee", false, false)
		assertCaps(t, byID, "deepseek-v4.1-flash-1214-uncensored-tee", false, false)
		assertCaps(t, byID, "vault", false, false)
		assertCaps(t, byID, "aliased", false, false)
		assertCaps(t, byID, "coord-nocaps-tee", false, false)
		if _, hasCaps := byID["coord-nocaps-tee"]["capabilities"]; hasCaps {
			t.Fatalf("coord-nocaps-tee should not gain capabilities map when ehbp is off: %+v", byID["coord-nocaps-tee"])
		}
		assertCaps(t, byID, "coord-caps-tee", false, false)
		assertCaps(t, byID, "coord-spoofed", false, false)
		assertCaps(t, byID, "plain-only", false, false)
	})

	t.Run("ehbp off and tee_sealed_only off", func(t *testing.T) {
		byID := fetchModels(t, false, false)
		assertCaps(t, byID, "secure-tee", false, false)
		assertCaps(t, byID, "deepseek-v4.1-flash-1214-uncensored-tee", false, false)
		assertCaps(t, byID, "coord-caps-tee", false, false)
		assertCaps(t, byID, "coord-spoofed", false, false)
	})
}

func TestStripModelsEHBPCapabilitySanitizesAndCreatesCaps(t *testing.T) {
	body := map[string]any{
		"data": []any{
			map[string]any{"id": "UPPER-TEE"},
			map[string]any{"id": "plain", "capabilities": map[string]any{"ehbp": false, "ehbp_required": "bogus"}},
			map[string]any{"id": "other", "capabilities": map[string]any{"ehbp": true, "ehbp_required": true}},
		},
	}
	stripModelsEHBPCapability(body, true)
	data := body["data"].([]any)
	if _, hasCaps := data[0].(map[string]any)["capabilities"]; hasCaps {
		t.Fatalf("stripModelsEHBPCapability should not create capabilities: %+v", data[0])
	}
	plainCaps := data[1].(map[string]any)["capabilities"].(map[string]any)
	if _, has := plainCaps["ehbp"]; has {
		t.Fatalf("plain ehbp=false should be stripped: %+v", plainCaps)
	}
	if _, has := plainCaps["ehbp_required"]; has {
		t.Fatalf("plain ehbp_required should be stripped: %+v", plainCaps)
	}
	otherCaps := data[2].(map[string]any)["capabilities"].(map[string]any)
	if otherCaps["ehbp"] != true {
		t.Fatalf("other ehbp=true should be kept: %+v", otherCaps)
	}
	if _, has := otherCaps["ehbp_required"]; has {
		t.Fatalf("other ehbp_required should be stripped: %+v", otherCaps)
	}

	annotateModelsEHBPRequired(body, isTEESlug)
	upperCaps := data[0].(map[string]any)["capabilities"].(map[string]any)
	if upperCaps["ehbp_required"] != true {
		t.Fatalf("UPPER-TEE caps=%+v, want ehbp_required=true", upperCaps)
	}
	if _, has := upperCaps["ehbp"]; has {
		t.Fatalf("UPPER-TEE caps should not invent ehbp: %+v", upperCaps)
	}
	if _, has := plainCaps["ehbp_required"]; has {
		t.Fatalf("plain ehbp_required should stay absent: %+v", plainCaps)
	}
	if _, has := otherCaps["ehbp_required"]; has {
		t.Fatalf("other ehbp_required should stay absent: %+v", otherCaps)
	}

	// Stripping again removes ehbp_required even on -tee slugs.
	stripModelsEHBPCapability(body, true)
	if _, has := upperCaps["ehbp_required"]; has {
		t.Fatalf("UPPER-TEE ehbp_required should be stripped: %+v", upperCaps)
	}
}
