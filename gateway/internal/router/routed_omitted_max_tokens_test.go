package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestRoutedOmittedMaxOutputTokensHelper(t *testing.T) {
	big := config.RouterBackendModelConfig{ID: "m", MaxOutputTokens: 65536}
	unset := config.RouterBackendModelConfig{ID: "d"}
	for _, tc := range []struct {
		name    string
		def     int64
		model   config.RouterBackendModelConfig
		ceiling int64
		want    int64
	}{
		{"default below ceiling", 0, big, 65536, 16384},
		{"configured below ceiling", 8192, big, 65536, 8192},
		{"ceiling below default", 0, big, 4096, 4096},
		{"default equals ceiling", 0, big, 16384, 16384},
		{"configured at max keeps ceiling", config.ModelMaxOutputTokensCeiling, big, 65536, 65536},
		{"model without max_output_tokens keeps ceiling", 0, unset, 32768, 32768},
		{"zero ceiling passes through", 0, big, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: config.Config{RouterBackend: config.RouterBackendConfig{DefaultOmittedMaxOutputTokens: tc.def}}}
			if got := s.routedOmittedMaxOutputTokens(tc.model, tc.ceiling); got != tc.want {
				t.Fatalf("got %d want %d", got, tc.want)
			}
		})
	}
}

// omittedCapHarness records, per request, the routed admit bound, the
// upstream output cap and the close, so tests can check all three agree.
type omittedCapHarness struct {
	h   http.Handler
	key string

	// admitClampTo, when > 0, makes the admit answer with a lower
	// MaxOutputTokens, as a balance clamp does.
	admitClampTo atomic.Int64

	mu         sync.Mutex
	admits     []routedBillingAdmitRequest
	upstreamMC []int64
	closes     []routedBillingCloseRequest
}

func (oh *omittedCapHarness) reset() {
	oh.mu.Lock()
	defer oh.mu.Unlock()
	oh.admits, oh.upstreamMC, oh.closes = nil, nil, nil
}

func newOmittedCapHarness(t *testing.T, defaultOmitted int64) *omittedCapHarness {
	t.Helper()
	oh := &omittedCapHarness{}
	var seq atomic.Int64
	// The upstream runs every request to its cap: it reports exactly
	// max_completion_tokens as completion tokens with finish_reason length.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model  string          `json:"model"`
			MC     json.RawMessage `json:"max_completion_tokens"`
			Stream bool            `json:"stream"`
		}
		_ = json.Unmarshal(raw, &body)
		var mc int64 = -1
		if len(body.MC) > 0 {
			_ = json.Unmarshal(body.MC, &mc)
		}
		oh.mu.Lock()
		oh.upstreamMC = append(oh.upstreamMC, mc)
		oh.mu.Unlock()
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"up-s\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"%s\"},\"finish_reason\":null}]}\n\n", body.Model, strings.Repeat("x", 64))
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"up-s\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n", body.Model)
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"up-s\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":%q,\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\ndata: [DONE]\n\n", body.Model, mc, 10+mc)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up", "object": "chat.completion", "created": 1700000000, "model": body.Model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": strings.Repeat("x", 64)}, "finish_reason": "length"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": mc, "total_tokens": 10 + mc},
		})
	}))
	t.Cleanup(upstream.Close)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			oh.mu.Lock()
			oh.admits = append(oh.admits, req)
			oh.mu.Unlock()
			maxOut := req.MaxOutputTokensBound
			if c := oh.admitClampTo.Load(); c > 0 && c < maxOut {
				maxOut = c
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: fmt.Sprintf("hold-%d", seq.Add(1)), AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: req.Day,
				MaxOutputTokens: maxOut, BoundCredits: req.MaxPromptTokensBound + maxOut,
				PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			oh.mu.Lock()
			oh.closes = append(oh.closes, req)
			oh.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": req.HoldID, "gross_credits": req.PromptTokens + req.CompletionTokens})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coord.URL
		cfg.Coordinator.OperatorURL = coord.URL
		cfg.Quotas.AccountDailyTokens = 10_000_000
		cfg.Features.ResponsesAPIEnabled = true
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstream.URL, APIKey: "router-secret-key", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2, CacheKeySecret: "router-cache-secret",
			BreakerFailureThreshold: 10, BreakerCooldownSeconds: 30,
			DefaultOmittedMaxOutputTokens: defaultOmitted,
			Models: []config.RouterBackendModelConfig{
				{ID: "acme/big-out", UpstreamID: "acme/big-out", OwnedBy: "acme", MaxOutputTokens: 65536, ContextWindow: 262144},
				{ID: "acme/small-out", UpstreamID: "acme/small-out", OwnedBy: "acme", MaxOutputTokens: 4096, ContextWindow: 32768},
			},
		}
	})
	oh.h = h
	oh.key = createAccountAndKey(t, store, cfg, "acct-omitted-cap")
	return oh
}

func (oh *omittedCapHarness) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+oh.key)
	req.Header.Set("Content-Type", "application/json")
	if path == "/v1/messages" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	rec := httptest.NewRecorder()
	oh.h.ServeHTTP(rec, req)
	return rec
}

// One request: the admit bound, the upstream max_completion_tokens and the
// close's completion tokens all equal want, so the close is never clamped
// by the hold (no unbilled upstream tokens).
func (oh *omittedCapHarness) expectCap(t *testing.T, path, body string, want int64) {
	t.Helper()
	oh.reset()
	rec := oh.post(t, path, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s: status=%d body=%s", path, body, rec.Code, rec.Body.String())
	}
	oh.mu.Lock()
	defer oh.mu.Unlock()
	if len(oh.admits) != 1 || len(oh.upstreamMC) != 1 || len(oh.closes) != 1 {
		t.Fatalf("%s %s: admits=%d upstream=%d closes=%d, want 1 each", path, body, len(oh.admits), len(oh.upstreamMC), len(oh.closes))
	}
	bound, upCap, closed := oh.admits[0].MaxOutputTokensBound, oh.upstreamMC[0], oh.closes[0]
	if bound != want || upCap != want {
		t.Fatalf("%s %s: hold bound=%d upstream cap=%d, want both %d", path, body, bound, upCap, want)
	}
	if closed.CompletionTokens != upCap || closed.CompletionTokens > bound {
		t.Fatalf("%s %s: close completion_tokens=%d (use_bound=%v), upstream generated %d under hold bound %d", path, body, closed.CompletionTokens, closed.UseBound, upCap, bound)
	}
}

// Omitted max_tokens on a high-ceiling model: the upstream cap and the hold
// bound are both min(default, ceiling); an explicit value up to the ceiling
// is unchanged; /v1/models still advertises the full ceiling.
func TestRoutedOmittedMaxTokensCapsUpstreamAndHoldTogether(t *testing.T) {
	oh := newOmittedCapHarness(t, 0)
	msg := `"messages":[{"role":"user","content":"hi"}]`
	cases := []struct {
		name, path, body string
		want             int64
	}{
		{"chat omitted", "/v1/chat/completions", `{"model":"acme/big-out",` + msg + `}`, 16384},
		{"chat null max_tokens", "/v1/chat/completions", `{"model":"acme/big-out","max_tokens":null,` + msg + `}`, 16384},
		{"chat null max_completion_tokens", "/v1/chat/completions", `{"model":"acme/big-out","max_completion_tokens":null,` + msg + `}`, 16384},
		{"chat stream:false omitted", "/v1/chat/completions", `{"model":"acme/big-out","stream":false,` + msg + `}`, 16384},
		{"chat streaming omitted", "/v1/chat/completions", `{"model":"acme/big-out","stream":true,` + msg + `}`, 16384},
		{"chat streaming explicit", "/v1/chat/completions", `{"model":"acme/big-out","stream":true,"max_tokens":40000,` + msg + `}`, 40000},
		{"chat explicit max_tokens above default", "/v1/chat/completions", `{"model":"acme/big-out","max_tokens":50000,` + msg + `}`, 50000},
		{"chat explicit max_completion_tokens at ceiling", "/v1/chat/completions", `{"model":"acme/big-out","max_completion_tokens":65536,` + msg + `}`, 65536},
		{"chat null max_tokens with explicit max_completion_tokens", "/v1/chat/completions", `{"model":"acme/big-out","max_tokens":null,"max_completion_tokens":20000,` + msg + `}`, 20000},
		{"chat explicit below default", "/v1/chat/completions", `{"model":"acme/big-out","max_tokens":100,` + msg + `}`, 100},
		{"chat explicit above ceiling is clamped", "/v1/chat/completions", `{"model":"acme/big-out","max_tokens":100000,` + msg + `}`, 65536},
		{"chat omitted on low-ceiling model", "/v1/chat/completions", `{"model":"acme/small-out",` + msg + `}`, 4096},
		{"responses omitted", "/v1/responses", `{"model":"acme/big-out","input":"hi"}`, 16384},
		{"responses explicit max_output_tokens", "/v1/responses", `{"model":"acme/big-out","input":"hi","max_output_tokens":40000}`, 40000},
		{"messages explicit max_tokens", "/v1/messages", `{"model":"acme/big-out","max_tokens":30000,` + msg + `}`, 30000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { oh.expectCap(t, tc.path, tc.body, tc.want) })
	}

	t.Run("models advertises full ceiling", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+oh.key)
		rec := httptest.NewRecorder()
		oh.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Data []struct {
				ID              string `json:"id"`
				MaxOutputTokens int64  `json:"max_output_tokens"`
				Capabilities    struct {
					MaxOutputTokens int64 `json:"max_output_tokens"`
				} `json:"capabilities"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range body.Data {
			if e.ID == "acme/big-out" {
				found = true
				if e.MaxOutputTokens != 65536 || e.Capabilities.MaxOutputTokens != 65536 {
					t.Fatalf("big-out advertises %d / capabilities %d, want 65536", e.MaxOutputTokens, e.Capabilities.MaxOutputTokens)
				}
			}
		}
		if !found {
			t.Fatalf("acme/big-out not listed: %s", rec.Body.String())
		}
	})
}

func TestRoutedOmittedMaxTokensHonoursConfiguredDefault(t *testing.T) {
	oh := newOmittedCapHarness(t, 8192)
	oh.expectCap(t, "/v1/chat/completions", `{"model":"acme/big-out","messages":[{"role":"user","content":"hi"}]}`, 8192)
	oh.expectCap(t, "/v1/responses", `{"model":"acme/big-out","input":"hi"}`, 8192)
	oh.expectCap(t, "/v1/chat/completions", `{"model":"acme/big-out","max_tokens":20000,"messages":[{"role":"user","content":"hi"}]}`, 20000)

	full := newOmittedCapHarness(t, config.ModelMaxOutputTokensCeiling)
	full.expectCap(t, "/v1/chat/completions", `{"model":"acme/big-out","messages":[{"role":"user","content":"hi"}]}`, 65536)
}

// EHBP: the hold bound always equals the cap sent to tee-router. Without
// X-Malibu-Max-Tokens both stay at the lane's ceiling (the omitted default
// does not apply, since the sealed body may name its own limit); with the
// header they follow it.
func TestEHBPRoutedOmittedMaxTokensHeaderCapsHoldAndTEE(t *testing.T) {
	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)

	var mu sync.Mutex
	var teeCaps, teeInternalCaps []string
	var bounds []int64
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
		case "/v1/chat/completions":
			mu.Lock()
			teeCaps = append(teeCaps, r.Header.Get(ehbpMaxTokensHeader))
			teeInternalCaps = append(teeInternalCaps, r.Header.Get(effectiveMaxOutputTokensHeader))
			mu.Unlock()
			_, respCtx, decErr := teeIdentity.DecryptFullRequestBody(r, 1<<20)
			if decErr != nil {
				ehbp.WriteProblemKeyConfig(w, decErr.Error())
				return
			}
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			encWriter, encErr := teeIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if encErr != nil {
				t.Errorf("SetupDerivedResponseEncryption: %v", encErr)
				return
			}
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = encWriter.Write([]byte(`{"id":"chatcmpl-ehbp","choices":[{"message":{"content":"ok"}}]}`))
			_ = encWriter.Finish()
			w.Header().Set(ehbpUsagePromptHdr, "5")
			w.Header().Set(ehbpUsageCompletionHdr, "3")
		default:
			http.NotFound(w, r)
		}
	}))
	defer teeSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			bounds = append(bounds, req.MaxOutputTokensBound)
			mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_ehbp_omit_" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: req.Day,
				MaxOutputTokens: req.MaxOutputTokensBound, BoundCredits: 100_000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	const model = "deepseek-v4.1-flash-uncensored-tee"
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: teeSrv.URL, APIKey: "tee-secret", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{{
				ID: model, UpstreamID: "deepseek-v4.1",
				MaxOutputTokens: 65536, ContextWindow: 131072,
				EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
			}},
		}
	})
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-ehbp-omit", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, _ := issueKey(t, store, cfg, "acct-ehbp-omit")
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()
	teeTransport, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model="+model))
	if err != nil {
		t.Fatal(err)
	}
	teeClient := &http.Client{Transport: teeTransport}

	for _, tc := range []struct {
		name, header string
		want         string
	}{
		// The EHBP lane's ceiling here is the model's 65536 lowered to
		// limits.max_tokens_per_request (32768 by default), as before. Without
		// the header the lane keeps that ceiling, not the omitted default:
		// the sealed body may carry an explicit max_tokens the gateway
		// cannot see, which tee-router would clamp to the header.
		{"header omitted keeps ceiling", "", "32768"},
		{"header below default", "1000", "1000"},
		{"header above default", "20000", "20000"},
		{"header at request limit", "32768", "32768"},
		{"header above request limit clamps", "100000", "32768"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			teeCaps, teeInternalCaps, bounds = nil, nil, nil
			mu.Unlock()
			req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(ehbpModelHeader, model)
			if tc.header != "" {
				req.Header.Set(ehbpMaxTokensHeader, tc.header)
			}
			resp, err := teeClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, body)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bounds) != 1 || len(teeCaps) != 1 {
				t.Fatalf("admits=%d tee requests=%d", len(bounds), len(teeCaps))
			}
			if fmt.Sprint(bounds[0]) != tc.want || teeCaps[0] != tc.want || teeInternalCaps[0] != tc.want {
				t.Fatalf("hold bound=%d tee %s=%q internal=%q, want all %s", bounds[0], ehbpMaxTokensHeader, teeCaps[0], teeInternalCaps[0], tc.want)
			}
		})
	}
}

// Offline admit prices the hold from MaxOutputTokensBound: an omitted
// request on a high-ceiling model now carries the omitted default, so it
// fits under a per-hold late-admit cap the full ceiling would exceed.
func TestRoutedOfflineAdmitOmittedDefaultAvoidsOverHoldCap(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv
	model := config.RouterBackendModelConfig{ID: offlineTestModel, MaxOutputTokens: 65536}
	omitted := s.routedOmittedMaxOutputTokens(model, 65536)
	if omitted != 16384 {
		t.Fatalf("omitted cap %d want 16384", omitted)
	}
	// Rates are 1 credit per token: bound = prompt + output.
	h.v2Prepaid("acct-off", "k", 100_000_000, false, v2Tiers(), 20_000)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct-off", "full", "k", 1_000, 65536), outage, ""); ok || s.offlineAdmit.outcomes["refused_over_hold_cap"] != 1 {
		t.Fatalf("full-ceiling bound admitted under a 20000 cap: %v", s.offlineAdmit.outcomes)
	}
	resp, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct-off", "omitted", "k", 1_000, omitted), outage, "")
	if !ok || resp.BoundCredits != 1_000+16384 || resp.MaxOutputTokens != 16384 {
		t.Fatalf("omitted-default offline admit: %+v ok=%v %v", resp, ok, s.offlineAdmit.outcomes)
	}
}

// An omitted request whose admit comes back with a lower MaxOutputTokens (a
// balance clamp) sends that lower value upstream, and the close stays within
// the hold.
func TestRoutedOmittedMaxTokensFollowsAdmitClamp(t *testing.T) {
	oh := newOmittedCapHarness(t, 0)
	oh.admitClampTo.Store(3000)
	rec := oh.post(t, "/v1/chat/completions", `{"model":"acme/big-out","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	oh.mu.Lock()
	defer oh.mu.Unlock()
	if len(oh.admits) != 1 || len(oh.closes) != 1 || len(oh.upstreamMC) == 0 {
		t.Fatalf("admits=%d closes=%d upstream=%d", len(oh.admits), len(oh.closes), len(oh.upstreamMC))
	}
	if oh.admits[0].MaxOutputTokensBound != 16384 {
		t.Fatalf("requested bound=%d want 16384", oh.admits[0].MaxOutputTokensBound)
	}
	for i, mc := range oh.upstreamMC {
		if mc != 3000 {
			t.Fatalf("upstream attempt %d cap=%d, want the clamped 3000", i, mc)
		}
	}
	if c := oh.closes[0].CompletionTokens; c != 3000 {
		t.Fatalf("close completion_tokens=%d want 3000", c)
	}
}
