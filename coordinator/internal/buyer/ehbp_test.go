package buyer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/pool"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
	"github.com/augstar/macprovider-ehbp"
	"github.com/rs/zerolog"
)

func registerEHBPProvider(t *testing.T, reg *pool.Registry, clock time.Time, providerID, assignedID, modelID string, serverID *ehbp.Identity) string {
	t.Helper()
	cfg, err := serverID.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	fp := ehbp.ConfigFingerprint(cfg)
	c1, c2 := net.Pipe()
	t.Cleanup(func() { c1.Close(); c2.Close() })

	p := pool.Provider{
		ProviderID: providerID, AssignedID: assignedID, Hostname: "ehbp-host.local",
		ModelID: modelID, ModelParamsB: 7, RAMGB: 16, MaxContextTokens: 4096, MaxConcurrency: 2,
		SlotsFree: 2, SlotsTotal: 2, Tier: pool.TierPinned, State: pool.StateReady,
		InferencePath: pool.InferencePathWSTunneled, SupportedModels: []string{modelID},
	}
	reg.RegisterAt(&p, c1, clock)
	ok, err := reg.SetEHBPKey(providerID, assignedID, base64.StdEncoding.EncodeToString(cfg), fp)
	if err != nil || !ok {
		t.Fatalf("SetEHBPKey(%v): %v", ok, err)
	}
	return fp
}

func TestBuyerEHBPKeyDiscoveryAndE2ERoundTripAnd422(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0).UTC()
	reg := pool.NewRegistry(nil)
	serverID, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	fp := registerEHBPProvider(t, reg, clock, "p-ehbp-1", "s-ehbp-1", "malibu/qwen3-32b", serverID)

	const promptCanary = "COORDINATOR-EHBP-PROMPT-CANARY"
	const replyCanary = "COORDINATOR-EHBP-REPLY-CANARY"

	var sawEHBPCtx bool
	var sawCipherWireBody bool
	relayFn := func(ctx context.Context, provider pool.Provider, requestID string, body []byte, stream bool) (*providerws.RelayStream, error) {
		sawEHBPCtx = providerws.IsEHBPEncoding(ctx)
		wireStr := string(body)
		// Wire envelope must not expose plaintext prompt.
		if strings.Contains(wireStr, promptCanary) {
			t.Fatalf("prompt canary leaked on wire: %q", wireStr)
		}
		parts := strings.SplitN(wireStr, ":", 4)
		if len(parts) != 4 || parts[0] != "ehbp1" {
			t.Fatalf("unexpected ehbp wire body: %q", wireStr)
		}
		sawCipherWireBody = true
		cipherBytes, err := base64.StdEncoding.DecodeString(parts[3])
		if err != nil {
			t.Fatalf("decode cipher b64: %v", err)
		}

		// Simulate provider node decrypting request & sealing response frames.
		fakeHTTPReq, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(cipherBytes))
		fakeHTTPReq.Header.Set(ehbp.EncapsulatedKeyHeader, parts[1])
		plainReq, respCtx, err := serverID.DecryptFullRequestBody(fakeHTTPReq, 1<<20)
		if err != nil {
			ch := make(chan providerws.InferenceResponseChunk)
			close(ch)
			done := make(chan providerws.InferenceResponseEnd, 1)
			done <- providerws.InferenceResponseEnd{
				Type: "inference_response_end", RequestID: requestID, Status: "error",
				Error: ehbpWSErrorKeyMismatch, ChunksSent: 0,
			}
			return &providerws.RelayStream{RequestID: requestID, Chunks: ch, Done: done, Errors: make(chan error, 1)}, nil
		}
		if !bytes.Contains(plainReq, []byte(promptCanary)) {
			t.Fatalf("provider failed to recover prompt canary: %s", plainReq)
		}

		var rawBuf bytes.Buffer
		respRec := httptest.NewRecorder()
		encWriter, err := serverID.SetupDerivedResponseEncryption(respRec, respCtx)
		if err != nil {
			t.Fatalf("SetupDerivedResponseEncryption: %v", err)
		}
		_, _ = encWriter.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + replyCanary + "\"}}]}\n\n"))
		encWriter.Flush()
		_ = encWriter.Finish()
		_ = rawBuf
		chunkBytes := respRec.Body.Bytes()
		nonceHex := respRec.Header().Get(ehbp.ResponseNonceHeader)
		half := len(chunkBytes) / 2
		ch := make(chan providerws.InferenceResponseChunk, 2)
		ch <- providerws.InferenceResponseChunk{
			Type: "inference_response_chunk", RequestID: requestID, Seq: 0,
			Data: "ehbp1:" + nonceHex + ":" + base64.StdEncoding.EncodeToString(chunkBytes[:half]),
		}
		ch <- providerws.InferenceResponseChunk{
			Type: "inference_response_chunk", RequestID: requestID, Seq: 1,
			Data: "ehbp1c:" + base64.StdEncoding.EncodeToString(chunkBytes[half:]),
		}
		close(ch)
		done := make(chan providerws.InferenceResponseEnd, 1)
		done <- providerws.InferenceResponseEnd{
			Type: "inference_response_end", RequestID: requestID, Status: "complete",
			ChunksSent: 2, Usage: json.RawMessage(`{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}`),
		}
		return &providerws.RelayStream{RequestID: requestID, Chunks: ch, Done: done, Errors: make(chan error, 1)}, nil
	}

	srv := NewServer(reg, zerolog.Nop(), clock,
		WithRelay(relayFn, 5*time.Second),
		WithGatewayServiceToken("gw-secret-tok"),
	)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	internalTS := httptest.NewServer(srv.InternalHandler())
	defer internalTS.Close()

	// 1. Public discovery endpoints
	transport, err := ehbp.NewTransport(ts.URL)
	if err != nil {
		t.Fatalf("ehbp.NewTransport: %v", err)
	}
	ehbpClient := &http.Client{Transport: transport}
	v1WKResp, err := http.Get(ts.URL + "/v1/.well-known/hpke-keys?model=malibu/qwen3-32b")
	if err != nil {
		t.Fatalf("GET /v1/.well-known/hpke-keys: %v", err)
	}
	_ = v1WKResp.Body.Close()
	if v1WKResp.StatusCode != http.StatusOK || v1WKResp.Header.Get(ehbpKeyIDHeader) != fp {
		t.Fatalf("v1/.well-known status=%d key=%q want %q", v1WKResp.StatusCode, v1WKResp.Header.Get(ehbpKeyIDHeader), fp)
	}

	// Internal endpoint requires service bearer.
	unauthInternal, err := http.Get(internalTS.URL + "/internal/ehbp/keys")
	if err != nil {
		t.Fatalf("unauth internal: %v", err)
	}
	_ = unauthInternal.Body.Close()
	if unauthInternal.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /internal/ehbp/keys, got %d", unauthInternal.StatusCode)
	}
	intReq, _ := http.NewRequest(http.MethodGet, internalTS.URL+"/internal/ehbp/keys?model=malibu/qwen3-32b", nil)
	intReq.Header.Set("Authorization", "Bearer gw-secret-tok")
	intResp, err := http.DefaultClient.Do(intReq)
	if err != nil {
		t.Fatalf("auth internal: %v", err)
	}
	_ = intResp.Body.Close()
	if intResp.StatusCode != http.StatusOK || intResp.Header.Get(ehbpKeyIDHeader) != fp {
		t.Fatalf("internal /internal/ehbp/keys status=%d key=%q", intResp.StatusCode, intResp.Header.Get(ehbpKeyIDHeader))
	}

	// 2. Encrypted E2E inference request & response decryption
	reqPayload := []byte(`{"model":"malibu/qwen3-32b","messages":[{"role":"user","content":"` + promptCanary + `"}],"stream":true}`)
	chatReq, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(reqPayload))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.Header.Set(ehbpModelHeader, "malibu/qwen3-32b")
	chatReq.Header.Set(ehbpKeyIDHeader, fp)
	resp, err := ehbpClient.Do(chatReq)
	if err != nil {
		t.Fatalf("ehbpClient.Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 OK, got %d: %s", resp.StatusCode, body)
	}
	if !sawEHBPCtx || !sawCipherWireBody {
		t.Fatalf("expected coordinator EHBP relay dispatch, ctx=%v wire=%v", sawEHBPCtx, sawCipherWireBody)
	}
	plainResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("decrypt response body: %v", err)
	}
	if !bytes.Contains(plainResp, []byte(replyCanary)) {
		t.Fatalf("decrypted response missing canary: %s", plainResp)
	}

	// 3. Stale X-Malibu-EHBP-Key-ID triggers 422 application/problem+json + no-prior-dispatch
	httpReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader([]byte("cipher")))
	httpReq.Header.Set("Content-Type", "application/octet-stream")
	httpReq.Header.Set(ehbp.EncapsulatedKeyHeader, hex.EncodeToString(make([]byte, 32)))
	httpReq.Header.Set(ehbpModelHeader, "malibu/qwen3-32b")
	httpReq.Header.Set(ehbpKeyIDHeader, "0000000000000000")
	staleResp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("stale request: %v", err)
	}
	defer staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on stale key id, got %d", staleResp.StatusCode)
	}
	if ct := staleResp.Header.Get("Content-Type"); ct != ehbp.ProblemJSONMediaType {
		t.Fatalf("expected %s, got %q", ehbp.ProblemJSONMediaType, ct)
	}
	if staleResp.Header.Get(settlementNoPriorDispatchHeader) != "1" {
		t.Fatalf("expected %s=1 on 422 key mismatch, got %q", settlementNoPriorDispatchHeader, staleResp.Header.Get(settlementNoPriorDispatchHeader))
	}

	// 4. Stale key accepted at lookup (no X-Malibu-EHBP-Key-ID): raw client gets 422 problem+json
	wrongID, _ := ehbp.NewIdentity()
	wrongCfg, _ := wrongID.MarshalConfig()
	wrongEncReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(reqPayload))
	wrongEncReq.Header.Set("Content-Type", "application/json")
	wrongEncCtx, err := wrongID.EncryptRequestWithContext(wrongEncReq)
	if err != nil {
		t.Fatalf("wrongID.EncryptRequestWithContext: %v", err)
	}
	_ = wrongEncCtx
	wrongEncReq.Header.Set(ehbpModelHeader, "malibu/qwen3-32b")
	rawMismatchResp, err := http.DefaultClient.Do(wrongEncReq)
	if err != nil {
		t.Fatalf("raw mismatch post: %v", err)
	}
	_ = rawMismatchResp.Body.Close()
	if rawMismatchResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected raw 422 from provider mismatch, got %d", rawMismatchResp.StatusCode)
	}
	if ct := rawMismatchResp.Header.Get("Content-Type"); ct != ehbp.ProblemJSONMediaType {
		t.Fatalf("expected %s, got %q", ehbp.ProblemJSONMediaType, ct)
	}

	// 5. ehbp.Transport initialized with stale key returns KeyConfigMismatch, then recovers after SyncServerPublicKey()!
	wrongTransport, err := ehbp.NewTransportWithConfig(ts.URL, wrongCfg)
	if err != nil {
		t.Fatalf("NewTransportWithConfig: %v", err)
	}
	autoRecoverClient := &http.Client{Transport: wrongTransport}
	recoverReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(reqPayload))
	recoverReq.Header.Set("Content-Type", "application/json")
	recoverReq.Header.Set(ehbpModelHeader, "malibu/qwen3-32b")
	_, mismatchErr := autoRecoverClient.Do(recoverReq)
	if !ehbp.IsKeyConfigError(mismatchErr) {
		t.Fatalf("expected IsKeyConfigError, got %v", mismatchErr)
	}
	if err := wrongTransport.SyncServerPublicKey(); err != nil {
		t.Fatalf("SyncServerPublicKey: %v", err)
	}
	recoverReq2, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(reqPayload))
	recoverReq2.Header.Set("Content-Type", "application/json")
	recoverReq2.Header.Set(ehbpModelHeader, "malibu/qwen3-32b")
	recoverReq2.Header.Set(ehbpKeyIDHeader, fp)
	recResp, err := autoRecoverClient.Do(recoverReq2)
	if err != nil {
		t.Fatalf("post after SyncServerPublicKey failed: %v", err)
	}
	defer recResp.Body.Close()
	recPlain, _ := io.ReadAll(recResp.Body)
	if recResp.StatusCode != http.StatusOK || !bytes.Contains(recPlain, []byte(replyCanary)) {
		t.Fatalf("expected 200 OK with canary after 422 recovery, got %d: %s", recResp.StatusCode, recPlain)
	}
}

func TestBuyerEHBPKeyDiscoveryExcludesOwnedProviderAndExcludeKeyID(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0).UTC()
	reg := pool.NewRegistry(nil)
	ownedID, _ := ehbp.NewIdentity()
	otherID, _ := ehbp.NewIdentity()
	ownedFP := registerEHBPProvider(t, reg, clock, "p-owned", "s-owned", "malibu/qwen3-32b", ownedID)
	otherFP := registerEHBPProvider(t, reg, clock, "p-other", "s-other", "malibu/qwen3-32b", otherID)

	// Give p-owned more free slots so it would normally be picked first.
	ownedSlots, otherSlots := 8, 1
	reg.ApplyStateUpdate("p-owned", "s-owned", pool.StateUpdate{State: pool.StateReady, SlotsFree: &ownedSlots, At: clock})
	reg.ApplyStateUpdate("p-other", "s-other", pool.StateUpdate{State: pool.StateReady, SlotsFree: &otherSlots, At: clock})

	srv := NewServer(
		reg,
		zerolog.Nop(),
		clock,
		WithGatewayServiceToken("gw-secret"),
		WithBuyerOwnershipLookup(func(_ context.Context, accountID string, _ []int64) (map[string]bool, error) {
			if accountID == "acct-owner" {
				return map[string]bool{"p-owned": true}, nil
			}
			return nil, nil
		}),
	)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Authenticated buyer who owns p-owned gets p-other's key (no 422 loop).
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/ehbp/keys?model=malibu/qwen3-32b", nil)
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("X-MacProvider-Account", "acct-owner")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/ehbp/keys: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var payload ehbpKeyJSONResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.KeyID != otherFP {
		t.Fatalf("expected owned provider key %q to be excluded and receive %q, got %q", ownedFP, otherFP, payload.KeyID)
	}

	// 2. Anonymous caller passing ?exclude_key_id=<ownedFP> also skips p-owned.
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/ehbp/keys?model=malibu/qwen3-32b&exclude_key_id="+ownedFP, nil)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET /v1/ehbp/keys exclude_key_id: %v", err)
	}
	defer resp2.Body.Close()
	var payload2 ehbpKeyJSONResponse
	_ = json.NewDecoder(resp2.Body).Decode(&payload2)
	if payload2.KeyID != otherFP {
		t.Fatalf("expected exclude_key_id=%q to return %q, got %q", ownedFP, otherFP, payload2.KeyID)
	}
}
