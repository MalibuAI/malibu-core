package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestGatewayEHBPCoordinatorAndTEERoutes(t *testing.T) {
	coordIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity coord: %v", err)
	}
	coordConfig, err := coordIdentity.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig coord: %v", err)
	}
	coordFP := ehbp.ConfigFingerprint(coordConfig)

	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity tee: %v", err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig tee: %v", err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)

	const coordPrompt = "GW-COORD-EHBP-PROMPT"
	const coordReply = "GW-COORD-EHBP-REPLY"
	const teePrompt = "GW-TEE-EHBP-PROMPT"
	const teeReply = "GW-TEE-EHBP-REPLY"

	// Mock TEE enclave running EHBP (`/.well-known/hpke-keys` + `/v1/chat/completions`)
	var teeForce422 atomic.Bool
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
			return
		case "/v1/chat/completions":
			if teeForce422.Load() {
				ehbp.WriteProblemKeyConfig(w, "tee rotated key")
				return
			}
			plainReq, respCtx, err := teeIdentity.DecryptFullRequestBody(r, 1<<20)
			if err != nil {
				ehbp.WriteProblemKeyConfig(w, err.Error())
				return
			}
			if !bytes.Contains(plainReq, []byte(teePrompt)) {
				t.Fatalf("tee decrypted request missing prompt: %s", plainReq)
			}
			if gotExp := r.Header.Get(ehbpExpectedModelHdr); gotExp != "deepseek-v4.1-flash-uncensored-tee" {
				t.Fatalf("unexpected %s=%q", ehbpExpectedModelHdr, gotExp)
			}
			if scope := r.Header.Get(ehbpCacheScopeHeader); !strings.HasPrefix(scope, "cs_") || strings.Contains(scope, "acct-ehbp") {
				t.Fatalf("tee cache scope = %q, want opaque cs_ token", scope)
			}
			if r.Header.Get("X-Request-ID") == "" {
				t.Fatal("tee request missing X-Request-ID")
			}
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			w.Header().Add("Trailer", ehbpUsageCachedPromptHdr)
			encWriter, err := teeIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				t.Fatalf("SetupDerivedResponseEncryption tee: %v", err)
			}
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = encWriter.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + teeReply + "\"}}]}\n\n"))
			encWriter.Flush()
			_, _ = encWriter.Write([]byte("data: [DONE]\n\n"))
			_ = encWriter.Finish()
			w.Header().Set(ehbpUsagePromptHdr, "11")
			w.Header().Set(ehbpUsageCachedPromptHdr, "4")
			w.Header().Set(ehbpUsageCompletionHdr, "7")
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer teeSrv.Close()

	// Mock coordinator (`/v1/ehbp/keys`, `/v1/chat/completions`, `/v1/models`, routed-billing)
	var coordSawChat atomic.Bool
	var closedReq routedBillingCloseRequest
	var routedAdmitCalls atomic.Int32
	var routedCloseCalls atomic.Int32
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{"id": "qwen/qwen3-8b", "object": "model", "owned_by": "macprovider"},
				},
			})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/ehbp/keys":
			writeJSON(w, http.StatusOK, ehbpKeyJSONPayload{
				KeyID:        coordFP,
				ConfigBase64: base64.StdEncoding.EncodeToString(coordConfig),
				ModelID:      "qwen/qwen3-8b",
				Boundary:     "provider",
			})
		case "/internal/routed-billing/admit":
			routedAdmitCalls.Add(1)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_ehbp_1", AccountID: "acct-ehbp", RequestID: "r1",
				Model: "deepseek-v4.1-flash-uncensored-tee", NormalizedModel: "deepseek-v4.1-flash-uncensored-tee",
				Funding: "prepaid", Day: "2026-12-07", BoundCredits: 500,
				PromptCacheHitRatePerMtok: 100,
			})
		case "/internal/routed-billing/close":
			routedCloseCalls.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&closedReq)
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 18})
		case "/v1/chat/completions":
			coordSawChat.Store(true)
			if r.Header.Get(ehbpKeyIDHeader) == "stale-key" {
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				ehbp.WriteProblemKeyConfig(w, "stale coordinator key")
				return
			}
			plainReq, respCtx, err := coordIdentity.DecryptFullRequestBody(r, 1<<20)
			if err != nil {
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				ehbp.WriteProblemKeyConfig(w, err.Error())
				return
			}
			if !bytes.Contains(plainReq, []byte(coordPrompt)) {
				t.Fatalf("coordinator decrypted missing prompt: %s", plainReq)
			}
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			encWriter, err := coordIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				t.Fatalf("SetupDerivedResponseEncryption coord: %v", err)
			}
			w.Header().Set(ehbpKeyIDHeader, coordFP)
			respJSON := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"content":"` + coordReply + `"}}]}`)
			_, _ = encWriter.Write(respJSON)
			_ = encWriter.Finish()
			w.Header().Set(ehbpUsagePromptHdr, "5")
			w.Header().Set(ehbpUsageCompletionHdr, "4")
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Features.AnthropicMessagesEnabled = true
		c.Features.ResponsesAPIEnabled = true
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:             true,
			BaseURL:             teeSrv.URL,
			APIKey:              "tee-secret",
			TimeoutSeconds:      10,
			MaxConcurrency:      4,
			PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{
				{
					ID:               "deepseek-v4.1-flash-uncensored-tee",
					UpstreamID:       "deepseek-v4.1",
					MaxOutputTokens:  1024,
					ContextWindow:    65536,
					EHBPEnabled:      true,
					EHBPUpstreamURL:  teeSrv.URL,
					EHBPEnclaveCache: true,
				},
			},
		}
	})
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID:        "acct-ehbp",
		Status:           "active",
		QuotaClass:       "default",
		ConcurrencyClass: "default",
		CreatedAt:        fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, _ := issueKey(t, store, cfg, "acct-ehbp")
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()

	// 1. Verify /v1/models advertises "ehbp": true on TEE model
	mReq, _ := http.NewRequest(http.MethodGet, gwSrv.URL+"/v1/models", nil)
	mReq.Header.Set("Authorization", "Bearer "+apiKey)
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	var modelsList struct {
		Data []struct {
			ID           string         `json:"id"`
			Capabilities map[string]any `json:"capabilities"`
		} `json:"data"`
	}
	_ = json.NewDecoder(mResp.Body).Decode(&modelsList)
	_ = mResp.Body.Close()
	foundEHBPModel := false
	for _, m := range modelsList.Data {
		if m.ID == "deepseek-v4.1-flash-uncensored-tee" && m.Capabilities["ehbp"] == true {
			foundEHBPModel = true
		}
	}
	if !foundEHBPModel {
		t.Fatalf("expected /v1/models to advertise ehbp:true on TEE model, got %+v", modelsList.Data)
	}

	// 2. Coordinator Mac node EHBP end-to-end roundtrip + /v1/ehbp/keys + header stripping
	coordTransport, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model=qwen/qwen3-8b"))
	if err != nil {
		t.Fatalf("NewTransport coord: %v", err)
	}
	coordClient := &http.Client{Transport: coordTransport}
	cReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"qwen/qwen3-8b","messages":[{"role":"user","content":"`+coordPrompt+`"}]}`))
	cReq.Header.Set("Authorization", "Bearer "+apiKey)
	cReq.Header.Set("Content-Type", "application/json")
	cReq.Header.Set(ehbpModelHeader, "qwen/qwen3-8b")
	cReq.Header.Set(ehbpKeyIDHeader, coordFP)
	cResp, err := coordClient.Do(cReq)
	if err != nil {
		t.Fatalf("coord EHBP post: %v", err)
	}
	cPlain, _ := io.ReadAll(cResp.Body)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || !bytes.Contains(cPlain, []byte(coordReply)) {
		t.Fatalf("coord EHBP status=%d body=%s", cResp.StatusCode, cPlain)
	}
	if got := cResp.Header.Get(malibuTEEHeader); got != "" {
		t.Fatalf("provider-boundary EHBP response carries %s = %q", malibuTEEHeader, got)
	}
	if cResp.Header.Get(ehbpBoundaryHeader) != "provider" {
		t.Fatalf("expected boundary=provider, got %q", cResp.Header.Get(ehbpBoundaryHeader))
	}
	if cResp.Header.Get(ehbpUsagePromptHdr) != "" || cResp.Header.Get(ehbpUsageCompletionHdr) != "" {
		t.Fatalf("usage headers must not leak to buyer")
	}
	if !coordSawChat.Load() {
		t.Fatal("coordinator /v1/chat/completions was not invoked")
	}

	// 2b. X-Malibu-Trust: tee and zdr never take the provider-boundary
	// coordinator path (malibu-core#40).
	for _, tier := range []string{"tee", "zdr"} {
		coordSawChat.Store(false)
		tReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"qwen/qwen3-8b","messages":[{"role":"user","content":"`+coordPrompt+`"}]}`))
		tReq.Header.Set("Authorization", "Bearer "+apiKey)
		tReq.Header.Set("Content-Type", "application/json")
		tReq.Header.Set(ehbpModelHeader, "qwen/qwen3-8b")
		tReq.Header.Set(ehbpKeyIDHeader, coordFP)
		tReq.Header.Set(malibuTrustHeader, tier)
		tResp, tErr := coordClient.Do(tReq)
		if tErr != nil {
			t.Fatalf("EHBP %s request: %v", tier, tErr)
		}
		tBody, _ := io.ReadAll(tResp.Body)
		_ = tResp.Body.Close()
		if tResp.StatusCode != http.StatusBadRequest || !bytes.Contains(tBody, []byte(privacyModeUnsatisfied)) {
			t.Fatalf("EHBP %s on provider-boundary model: status=%d body=%s", tier, tResp.StatusCode, tBody)
		}
		if coordSawChat.Load() {
			t.Fatalf("EHBP %s request reached the coordinator", tier)
		}
	}

	// 3. TEE Enclave EHBP end-to-end roundtrip + routed billing close with numeric trailers
	teeTransport, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model=deepseek-v4.1-flash-uncensored-tee"))
	if err != nil {
		t.Fatalf("NewTransport tee: %v", err)
	}
	teeClient := &http.Client{Transport: teeTransport}
	tReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"`+teePrompt+`"}],"stream":true}`))
	tReq.Header.Set("Authorization", "Bearer "+apiKey)
	tReq.Header.Set("Content-Type", "application/json")
	tReq.Header.Set(ehbpModelHeader, "deepseek-v4.1-flash-uncensored-tee")
	tReq.Header.Set(ehbpMaxTokensHeader, strconv.FormatInt(512, 10))
	tReq.Header.Set(malibuTrustHeader, "tee")
	tResp, err := teeClient.Do(tReq)
	if err != nil {
		t.Fatalf("tee EHBP post: %v", err)
	}
	tPlain, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK || !bytes.Contains(tPlain, []byte(teeReply)) {
		t.Fatalf("tee EHBP status=%d body=%s", tResp.StatusCode, tPlain)
	}
	if tResp.Header.Get(malibuTrustHeader) != "tee" {
		t.Fatalf("EHBP tee response missing %s, got %q", malibuTrustHeader, tResp.Header.Get(malibuTrustHeader))
	}
	if tResp.Header.Get(ehbpBoundaryHeader) != "proxy" {
		t.Fatalf("expected boundary=proxy, got %q", tResp.Header.Get(ehbpBoundaryHeader))
	}
	if got := tResp.Header.Get(malibuTEEHeader); got != "v=1; ehbp=rfc9458; attestation=client-verify; upstream=tls-unmeasured" {
		t.Fatalf("EHBP tee response %s = %q", malibuTEEHeader, got)
	}
	if routedAdmitCalls.Load() != 1 || routedCloseCalls.Load() != 1 {
		t.Fatalf("expected routed billing admit=1 close=1, got %d/%d", routedAdmitCalls.Load(), routedCloseCalls.Load())
	}
	if closedReq.PromptTokens != 11 || closedReq.CachedPromptTokens != 4 || closedReq.CompletionTokens != 7 || closedReq.UseBound || closedReq.SettleReason != "completed" {
		t.Fatalf("unexpected routed billing close payload: %+v", closedReq)
	}

	// 4. TEE 422 closes hold cleanly with reason ehbp_key_mismatch and returns KEY_CONFIG_MISMATCH
	teeForce422.Store(true)
	tReq422, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"`+teePrompt+`"}]}`))
	tReq422.Header.Set("Authorization", "Bearer "+apiKey)
	tReq422.Header.Set("Content-Type", "application/json")
	tReq422.Header.Set(ehbpModelHeader, "deepseek-v4.1-flash-uncensored-tee")
	_, mismatchErr := teeClient.Do(tReq422)
	if !ehbp.IsKeyConfigError(mismatchErr) {
		t.Fatalf("expected IsKeyConfigError on TEE 422, got %v", mismatchErr)
	}
	if routedCloseCalls.Load() != 2 || closedReq.SettleReason != "ehbp_key_mismatch" {
		t.Fatalf("expected second routed close reason=ehbp_key_mismatch, got calls=%d reason=%q", routedCloseCalls.Load(), closedReq.SettleReason)
	}

	// 5. On an enclave-cache route, a non-chat family is refused before any
	// hold with a permanent 400, and repeated refusals never trip the
	// shared breaker: chat keeps working.
	teeForce422.Store(false)
	admitsBefore := routedAdmitCalls.Load()
	for i := 0; i < 6; i++ {
		rReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","input":"x"}`))
		rReq.Header.Set("Authorization", "Bearer "+apiKey)
		rReq.Header.Set("Content-Type", "application/json")
		rReq.Header.Set(ehbpModelHeader, "deepseek-v4.1-flash-uncensored-tee")
		rResp, rErr := teeClient.Do(rReq)
		if rErr != nil {
			t.Fatalf("responses on enclave-cache route: %v", rErr)
		}
		rBody, _ := io.ReadAll(rResp.Body)
		_ = rResp.Body.Close()
		if got := rResp.Header.Get(malibuTEEHeader); got != "" {
			t.Fatalf("TEE route error response carries %s = %q", malibuTEEHeader, got)
		}
		if rResp.StatusCode != http.StatusBadRequest || !bytes.Contains(rBody, []byte(enclaveCacheRouteUnsupported)) {
			t.Fatalf("responses on enclave-cache route: status=%d body=%s", rResp.StatusCode, rBody)
		}
	}
	if routedAdmitCalls.Load() != admitsBefore {
		t.Fatalf("refused families placed holds: admits %d -> %d", admitsBefore, routedAdmitCalls.Load())
	}
	chatReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"`+teePrompt+`"}]}`))
	chatReq.Header.Set("Authorization", "Bearer "+apiKey)
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.Header.Set(ehbpModelHeader, "deepseek-v4.1-flash-uncensored-tee")
	chatResp, chatErr := teeClient.Do(chatReq)
	if chatErr != nil {
		t.Fatalf("chat after refusals: %v", chatErr)
	}
	_, _ = io.ReadAll(chatResp.Body)
	_ = chatResp.Body.Close()
	if chatResp.StatusCode != http.StatusOK {
		t.Fatalf("chat after refused families: status=%d (breaker tripped?)", chatResp.StatusCode)
	}
}

func TestEHBPMessagesEarlyErrorsAreAnthropicShaped(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Features.AnthropicMessagesEnabled = true
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 1 << 20}
	})
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-ehbp-msg", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, _ := issueKey(t, store, cfg, "acct-ehbp-msg")
	for path, anthropic := range map[string]bool{"/v1/messages": true, "/v1/chat/completions": false} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("ciphertext"))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(ehbp.EncapsulatedKeyHeader, "not-a-key")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || !strings.Contains(body, "invalid_ehbp_encapsulated_key") {
			t.Fatalf("%s: status=%d body=%s", path, rec.Code, body)
		}
		if got := strings.Contains(body, `"type":"error"`); got != anthropic {
			t.Fatalf("%s: anthropic shape=%v body=%s", path, got, body)
		}
	}
	// An auth refusal from a shared helper is Anthropic-shaped as well.
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("ciphertext"))
		req.Header.Set("Authorization", "Bearer mpk_not_a_real_key")
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(ehbp.EncapsulatedKeyHeader, "not-a-key")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"type":"error"`) {
			t.Fatalf("auth refusal: status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	// A refusal from handleChatCompletions itself (before the EHBP handler)
	// is Anthropic-shaped on /v1/messages too.
	for path, anthropic := range map[string]bool{"/v1/messages": true, "/v1/chat/completions": false} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("ciphertext"))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(ehbp.EncapsulatedKeyHeader, "not-a-key")
		req.Header.Set(malibuTrustHeader, "bogus")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || !strings.Contains(body, invalidTrustHeader) {
			t.Fatalf("%s trust: status=%d body=%s", path, rec.Code, body)
		}
		if got := strings.Contains(body, `"type":"error"`); got != anthropic {
			t.Fatalf("%s trust: anthropic shape=%v body=%s", path, got, body)
		}
	}
}

func TestEHBPCacheScopeIsOpaqueAndStable(t *testing.T) {
	m := &routerBackendManager{cacheSecret: []byte("secret-a")}
	a := m.ehbpCacheScope("acct-1", "key:k1", 1)
	if a == "" || a != m.ehbpCacheScope("acct-1", "key:k1", 1) || a == m.ehbpCacheScope("acct-2", "key:k1", 1) || strings.Contains(a, "acct") {
		t.Fatalf("scope = %q", a)
	}
	if a == m.ehbpCacheScope("acct-1", "key:k2", 1) {
		t.Fatal("two keys of one account must not share a cache scope")
	}
	if a == m.ehbpCacheScope("acct-1", "key:k1", 2) {
		t.Fatal("scope must rotate with the epoch")
	}
	if (&routerBackendManager{cacheSecret: []byte("secret-b")}).ehbpCacheScope("acct-1", "key:k1", 1) == a {
		t.Fatal("scope must depend on the gateway secret")
	}
	if m.ehbpCacheScope("", "key:k1", 1) != "" || m.ehbpCacheScope("acct-1", "", 1) != "" || (*routerBackendManager)(nil).ehbpCacheScope("acct-1", "key:k1", 1) != "" {
		t.Fatal("empty account, credential or manager must give no scope")
	}
}

func TestTEERouterErrorCode(t *testing.T) {
	if got := teeRouterErrorCode([]byte(`{"error":{"type":"invalid_request_error","code":"zdr_stateful_unsupported","message":"x"}}`)); got != zdrStatefulUnsupported {
		t.Fatalf("code = %q", got)
	}
	for _, raw := range []string{``, `not json`, `{"error":"x"}`, `{"code":"zdr_stateful_unsupported"}`} {
		if got := teeRouterErrorCode([]byte(raw)); got != "" {
			t.Fatalf("%q: code = %q", raw, got)
		}
	}
}

func TestEHBPCacheScopeOnlyForOptedInRoute(t *testing.T) {
	s := &Server{routerBackend: &routerBackendManager{cacheSecret: []byte("secret")}, now: func() time.Time { return time.Unix(86400*3, 0) }}
	subject := usageSubject{AccountID: "acct", CacheScope: "key:k1"}
	if got := ehbpCacheScopeFor(s, config.RouterBackendModelConfig{EHBPEnabled: true}, subject); got != "" {
		t.Fatalf("scope sent for a route without ehbp_enclave_cache: %q", got)
	}
	if got := ehbpCacheScopeFor(s, config.RouterBackendModelConfig{EHBPEnabled: true, EHBPEnclaveCache: true}, subject); !strings.HasPrefix(got, "cs_") {
		t.Fatalf("opted-in scope = %q", got)
	}
}

func TestEHBPAnthropicErrorWriterRewritesOpenAIErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	ew := newEHBPAnthropicErrorWriter(rec)
	writeError(ew, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "Invalid API key")
	ew.finish()
	body := rec.Body.String()
	if rec.Code != http.StatusUnauthorized || !strings.Contains(body, `"type":"error"`) || !strings.Contains(body, "invalid_api_key") {
		t.Fatalf("rewrite: status=%d body=%s", rec.Code, body)
	}
	// Anthropic-shaped errors and non-JSON bodies pass through unchanged.
	rec = httptest.NewRecorder()
	ew = newEHBPAnthropicErrorWriter(rec)
	writeAnthropicMessagesError(ew, http.StatusBadRequest, "invalid_request_error", "x", "m")
	ew.finish()
	if !strings.Contains(rec.Body.String(), `"type":"error"`) || strings.Count(rec.Body.String(), `"type":"error"`) != 1 {
		t.Fatalf("anthropic passthrough: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	ew = newEHBPAnthropicErrorWriter(rec)
	ew.Header().Set("Content-Type", "message/ohttp-res")
	ew.WriteHeader(http.StatusBadRequest)
	_, _ = ew.Write([]byte("ciphertext"))
	ew.finish()
	if rec.Code != http.StatusBadRequest || rec.Body.String() != "ciphertext" {
		t.Fatalf("encrypted passthrough: status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestEHBPRoutedBalanceClampForwardsClampedMaxTokens(t *testing.T) {
	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity tee: %v", err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig tee: %v", err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)

	var seenMaxTokens atomic.Value
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
		case "/v1/chat/completions":
			seenMaxTokens.Store(r.Header.Get(ehbpMaxTokensHeader))
			_, respCtx, decErr := teeIdentity.DecryptFullRequestBody(r, 1<<20)
			if decErr != nil {
				ehbp.WriteProblemKeyConfig(w, decErr.Error())
				return
			}
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			encWriter, encErr := teeIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if encErr != nil {
				t.Fatalf("SetupDerivedResponseEncryption: %v", encErr)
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

	var admitCount atomic.Int32
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			admitCount.Add(1)
			if !req.ClampOutputTokens {
				writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_balance", "Insufficient prepaid balance")
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_ehbp_clamp", AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: req.Day,
				MaxOutputTokens: 2048, BoundCredits: 500,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: teeSrv.URL, APIKey: "tee-secret", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{{
				ID: "deepseek-v4.1-flash-uncensored-tee", UpstreamID: "deepseek-v4.1",
				MaxOutputTokens: 65536, ContextWindow: 131072,
				EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
			}},
		}
	})
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-ehbp-clamp", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, _ := issueKey(t, store, cfg, "acct-ehbp-clamp")
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()

	teeTransport, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model=deepseek-v4.1-flash-uncensored-tee"))
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	teeClient := &http.Client{Transport: teeTransport}
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ehbpModelHeader, "deepseek-v4.1-flash-uncensored-tee")
	resp, err := teeClient.Do(req)
	if err != nil {
		t.Fatalf("teeClient.Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("EHBP clamped status=%d body=%s", resp.StatusCode, body)
	}
	if admitCount.Load() != 2 {
		t.Fatalf("admitCount=%d want 2", admitCount.Load())
	}
	if gotMax, _ := seenMaxTokens.Load().(string); gotMax != "2048" {
		t.Fatalf("TEE %s=%q want 2048", ehbpMaxTokensHeader, gotMax)
	}
}

// TestEHBPRoutedQueuesForSlotThenServes covers the EHBP routed path with the
// slot queue on: a request waits for the held slot and is served once it
// frees; with the queue full it gets 429 routed_backend_busy + Retry-After.
func TestEHBPRoutedQueuesForSlotThenServes(t *testing.T) {
	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity tee: %v", err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig tee: %v", err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
		case "/v1/chat/completions":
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

	var admitCount atomic.Int32
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			admitCount.Add(1)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_ehbp_queue_" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: req.Day,
				MaxOutputTokens: 2048, BoundCredits: 500,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	const model = "deepseek-v4.1-flash-uncensored-tee"
	var srv *Server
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
	}, func(s *Server) { srv = s })
	srv.routerBackend.slots = newRoutedSlotPool(1, 5*time.Second, 1)
	pool := srv.routerBackend.slots
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-ehbp-queue", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, _ := issueKey(t, store, cfg, "acct-ehbp-queue")
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()
	teeTransport, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model="+model))
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	teeClient := &http.Client{Transport: teeTransport}
	do := func() (int, string, string) {
		req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ehbpModelHeader, model)
		resp, err := teeClient.Do(req)
		if err != nil {
			return 0, err.Error(), ""
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(body), resp.Header.Get("Retry-After")
	}

	hold, ok := acq(pool, context.Background(), nil, false)
	if !ok {
		t.Fatal("could not take the global slot")
	}
	queued := make(chan int, 1)
	go func() {
		code, body, _ := do()
		if code != http.StatusOK {
			t.Errorf("queued EHBP request: %d %s", code, body)
		}
		queued <- code
	}()
	waitForDepth(t, pool, 1)
	if admitCount.Load() != 0 {
		t.Fatal("a queued EHBP request must not reach admission before it has a slot")
	}
	code, body, retryAfter := do()
	if code != http.StatusTooManyRequests || !strings.Contains(body, "routed_backend_busy") || retryAfter != "5" {
		t.Fatalf("full queue: %d retry-after=%q %s", code, retryAfter, body)
	}
	hold()
	select {
	case <-queued:
	case <-time.After(10 * time.Second):
		t.Fatal("queued EHBP request was not served")
	}
	if admitCount.Load() != 1 {
		t.Fatalf("admitCount=%d want 1", admitCount.Load())
	}
	assertPoolIdle(t, pool)
}

func TestEHBPResellerChildBlockedModels(t *testing.T) {
	coordIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity coord: %v", err)
	}
	coordConfig, err := coordIdentity.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig coord: %v", err)
	}
	coordFP := ehbp.ConfigFingerprint(coordConfig)

	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity tee: %v", err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig tee: %v", err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)

	const (
		paidModel        = "paid-model-tee"
		blockedModel     = "blocked-model-free"
		blockedAlias     = "stealth-tee-alias"
		unconfiguredFree = "unconfigured-free"
	)

	var teeChatCalls atomic.Int32
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
		case "/v1/chat/completions":
			teeChatCalls.Add(1)
			_, respCtx, err := teeIdentity.DecryptFullRequestBody(r, 1<<20)
			if err != nil {
				ehbp.WriteProblemKeyConfig(w, err.Error())
				return
			}
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			encWriter, err := teeIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				t.Errorf("SetupDerivedResponseEncryption: %v", err)
				return
			}
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = encWriter.Write([]byte(`{"id":"chatcmpl-ok","choices":[{"message":{"content":"ok"}}]}`))
			_ = encWriter.Finish()
			w.Header().Set(ehbpUsagePromptHdr, "5")
			w.Header().Set(ehbpUsageCompletionHdr, "3")
		default:
			http.NotFound(w, r)
		}
	}))
	defer teeSrv.Close()

	var admitCalls atomic.Int32
	var coordChatCalls atomic.Int32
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
				ModelID:      unconfiguredFree,
				Boundary:     "provider",
			})
		case "/internal/routed-billing/admit":
			n := admitCalls.Add(1)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_ehbp_child_" + strconv.Itoa(int(n)), AccountID: "acct-ehbp-child", RequestID: "r-" + strconv.Itoa(int(n)),
				Model: paidModel, NormalizedModel: paidModel, Funding: "prepaid", Day: "2026-12-07", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		case "/v1/chat/completions":
			coordChatCalls.Add(1)
			_, respCtx, err := coordIdentity.DecryptFullRequestBody(r, 1<<20)
			if err != nil {
				ehbp.WriteProblemKeyConfig(w, err.Error())
				return
			}
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			encWriter, err := coordIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				t.Errorf("SetupDerivedResponseEncryption coord: %v", err)
				return
			}
			w.Header().Set(ehbpKeyIDHeader, coordFP)
			_, _ = encWriter.Write([]byte(`{"id":"chatcmpl-coord","choices":[{"message":{"content":"coord-ok"}}]}`))
			_ = encWriter.Finish()
			w.Header().Set(ehbpUsagePromptHdr, "5")
			w.Header().Set(ehbpUsageCompletionHdr, "3")
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 1 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:             true,
			BaseURL:             teeSrv.URL,
			APIKey:              "tee-secret",
			TimeoutSeconds:      10,
			MaxConcurrency:      4,
			PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{
				{
					ID:              paidModel,
					MaxOutputTokens: 256,
					ContextWindow:   8192,
					EHBPEnabled:     true,
					EHBPUpstreamURL: teeSrv.URL,
				},
				{
					ID:              blockedModel,
					Aliases:         []string{blockedAlias},
					MaxOutputTokens: 256,
					ContextWindow:   8192,
					EHBPEnabled:     true,
					EHBPUpstreamURL: teeSrv.URL,
				},
			},
		}
	}, func(s *Server) { srv = s })

	// Sanity check precondition: alias itself must NOT be caught by the pre-match check,
	// so case (b) specifically proves the post-match teeModel.ID check blocks alias bypasses.
	if srv.isResellerChildBlockedModel(blockedAlias) {
		t.Fatalf("expected alias %q not to be directly blocked before model resolution", blockedAlias)
	}
	if !srv.isResellerChildBlockedModel(blockedModel) {
		t.Fatalf("expected %q to be recognized as a blocked model", blockedModel)
	}
	if !srv.isResellerChildBlockedModel(unconfiguredFree) {
		t.Fatalf("expected %q to be recognized as a blocked model", unconfiguredFree)
	}
	if _, isTEE, err := srv.matchEHBPTEEModel(context.Background(), unconfiguredFree); err != nil || isTEE {
		t.Fatalf("expected %q to be non-TEE so pre-match guard is independently falsified: isTEE=%v err=%v", unconfiguredFree, isTEE, err)
	}

	ctx := context.Background()
	acctID := "acct-ehbp-child"
	if err := store.CreateAccount(ctx, storage.Account{
		AccountID: acctID, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	normalKey, _ := issueKey(t, store, cfg, acctID)

	km := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret)
	childKey, childRec, err := km.GenerateResellerChild(acctID)
	if err != nil {
		t.Fatalf("GenerateResellerChild: %v", err)
	}
	if err := store.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key:                childRec,
		AllowedModels:      []string{},
		DefaultTrustTier:   "standard",
		Actor:              "operator",
		RequestID:          "req-ehbp-child-setup",
		MaxActiveChildKeys: 10,
		MintLimitPerMinute: 10,
		MintLimitPerDay:    100,
	}, fixedNow()); err != nil {
		t.Fatalf("CreateResellerKeyAtomic: %v", err)
	}

	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()

	sendEHBP := func(key, model string) (int, string) {
		t.Helper()
		tr, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model="+model))
		if err != nil {
			t.Fatalf("NewTransport(%s): %v", model, err)
		}
		client := &http.Client{Transport: tr}
		req, err := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ehbpModelHeader, model)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do(%s): %v", model, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	// (a) Reseller child key calling blocked/free-tier model returns 403 and never dispatches or opens a hold.
	if status, body := sendEHBP(childKey, blockedModel); status != http.StatusForbidden ||
		!strings.Contains(body, errCodeChildKeyForbidden) ||
		!strings.Contains(body, "Free-tier models are not allowed for this child key") {
		t.Fatalf("(a) blocked model: got status=%d body=%s", status, body)
	}
	if admitCalls.Load() != 0 || teeChatCalls.Load() != 0 || coordChatCalls.Load() != 0 {
		t.Fatalf("(a) unexpected side effects: admit=%d tee=%d coord=%d", admitCalls.Load(), teeChatCalls.Load(), coordChatCalls.Load())
	}

	// (a2) Reseller child key calling a non-TEE free-tier model returns 403 and never dispatches
	// to either the coordinator or upstream (independently falsifies the pre-match check in handleEHBPChat).
	if status, body := sendEHBP(childKey, unconfiguredFree); status != http.StatusForbidden ||
		!strings.Contains(body, errCodeChildKeyForbidden) ||
		!strings.Contains(body, "Free-tier models are not allowed for this child key") {
		t.Fatalf("(a2) non-TEE blocked model: got status=%d body=%s", status, body)
	}
	if admitCalls.Load() != 0 || teeChatCalls.Load() != 0 || coordChatCalls.Load() != 0 {
		t.Fatalf("(a2) unexpected side effects: admit=%d tee=%d coord=%d", admitCalls.Load(), teeChatCalls.Load(), coordChatCalls.Load())
	}

	// (b) Reseller child key calling an alias that resolves to a blocked/free-tier model returns 403 and never dispatches or opens a hold.
	if status, body := sendEHBP(childKey, blockedAlias); status != http.StatusForbidden ||
		!strings.Contains(body, errCodeChildKeyForbidden) ||
		!strings.Contains(body, "Free-tier models are not allowed for this child key") {
		t.Fatalf("(b) alias bypass: got status=%d body=%s", status, body)
	}
	if admitCalls.Load() != 0 || teeChatCalls.Load() != 0 || coordChatCalls.Load() != 0 {
		t.Fatalf("(b) unexpected side effects: admit=%d tee=%d coord=%d", admitCalls.Load(), teeChatCalls.Load(), coordChatCalls.Load())
	}

	// (c) Reseller child key calling an allowed paid model is NOT blocked.
	if status, body := sendEHBP(childKey, paidModel); status != http.StatusOK || !strings.Contains(body, "chatcmpl-ok") {
		t.Fatalf("(c) allowed paid model: got status=%d body=%s", status, body)
	}
	if admitCalls.Load() != 1 || teeChatCalls.Load() != 1 || coordChatCalls.Load() != 0 {
		t.Fatalf("(c) unexpected dispatch counts: admit=%d tee=%d coord=%d", admitCalls.Load(), teeChatCalls.Load(), coordChatCalls.Load())
	}

	// (d) Non-child key calling the free-tier model is unaffected.
	if status, body := sendEHBP(normalKey, blockedModel); status != http.StatusOK || !strings.Contains(body, "chatcmpl-ok") {
		t.Fatalf("(d) non-child key on free-tier model: got status=%d body=%s", status, body)
	}
	if admitCalls.Load() != 2 || teeChatCalls.Load() != 2 || coordChatCalls.Load() != 0 {
		t.Fatalf("(d) unexpected dispatch counts: admit=%d tee=%d coord=%d", admitCalls.Load(), teeChatCalls.Load(), coordChatCalls.Load())
	}
}
