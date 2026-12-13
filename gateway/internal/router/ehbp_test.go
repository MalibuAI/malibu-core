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

	"github.com/augstar/macprovider-ehbp"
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
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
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
					ID:              "deepseek-v4.1-flash-uncensored-tee",
					UpstreamID:      "deepseek-v4.1",
					MaxOutputTokens: 1024,
					ContextWindow:   65536,
					EHBPEnabled:     true,
					EHBPUpstreamURL: teeSrv.URL,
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
	if routedAdmitCalls.Load() != 1 || routedCloseCalls.Load() != 1 {
		t.Fatalf("expected routed billing admit=1 close=1, got %d/%d", routedAdmitCalls.Load(), routedCloseCalls.Load())
	}
	if closedReq.PromptTokens != 11 || closedReq.CompletionTokens != 7 || closedReq.UseBound || closedReq.SettleReason != "completed" {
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
}
