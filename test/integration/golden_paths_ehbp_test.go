package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// TestGoldenPath_InferenceLoop_EHBP_SeededDB proves the end-to-end EHBP
// provider path across real gateway + coordinator + seeded SQLite DBs:
//   - /v1/models advertises capabilities.ehbp = true for EHBP providers
//   - /.well-known/hpke-keys returns the provider's RFC 9458 key config
//   - missing X-Malibu-EHBP-Key-ID returns 422 urn:ietf:params:ehbp:error:key-config
//   - encrypted POST /v1/chat/completions decrypts cleanly with authenticated EOF
//   - coordinator request_log marks rewards_excluded=1 and positive_verification_excluded=1
func TestGoldenPath_InferenceLoop_EHBP_SeededDB(t *testing.T) {
	const modelID = "llama-3.2-3b-instruct"
	providerID := "ehbp-golden-provider-1"

	ehbpID, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("new ehbp identity: %v", err)
	}
	pubCfg, err := ehbpID.MarshalConfig()
	if err != nil {
		t.Fatalf("marshal ehbp config: %v", err)
	}
	keyID := ehbp.ConfigFingerprint(pubCfg)

	s := newScenario(t, scenarioOpts{
		seedAccount:               true,
		providerID:                providerID,
		externalWebSocketProvider: true,
		gatewayConfig: func(_ *scenario, cfg map[string]any) {
			features, _ := cfg["features"].(map[string]any)
			if features == nil {
				features = map[string]any{}
				cfg["features"] = features
			}
			features["ehbp"] = map[string]any{
				"enabled":           true,
				"max_request_bytes": 2097152,
			}
		},
	})
	defer s.shutdown()

	wsCtx, wsCancel := context.WithCancel(s.rootCtx)
	defer wsCancel()
	go runEHBPTestWSProvider(t, wsCtx, s.coordProvURL, s.providerToken, providerID, modelID, ehbpID, pubCfg, keyID)
	s.waitForProviderReady(providerID)

	// 1. /v1/models advertises capabilities.ehbp = true on the provider model.
	modelsReq, err := http.NewRequest(http.MethodGet, s.gatewayBaseURL+"/v1/models", nil)
	if err != nil {
		t.Fatalf("models req: %v", err)
	}
	modelsReq.Header.Set("Authorization", "Bearer "+s.apiKey)
	modelsResp, err := http.DefaultClient.Do(modelsReq)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	modelsBody, _ := io.ReadAll(modelsResp.Body)
	modelsResp.Body.Close()
	if modelsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models status=%d body=%s", modelsResp.StatusCode, string(modelsBody))
	}
	var modelsDoc struct {
		Data []struct {
			ID           string         `json:"id"`
			Capabilities map[string]any `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(modelsBody, &modelsDoc); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	sawEHBPModel := false
	for _, m := range modelsDoc.Data {
		if m.ID == modelID && m.Capabilities["ehbp"] == true {
			sawEHBPModel = true
		}
	}
	if !sawEHBPModel {
		t.Fatalf("expected /v1/models to advertise capabilities.ehbp=true for %s, got %s", modelID, string(modelsBody))
	}

	// 2. Discover RFC 9458 key config via /.well-known/hpke-keys.
	keyResp, err := http.Get(s.gatewayBaseURL + "/.well-known/hpke-keys?model=" + modelID)
	if err != nil {
		t.Fatalf("GET /.well-known/hpke-keys: %v", err)
	}
	keyBytes, _ := io.ReadAll(keyResp.Body)
	keyResp.Body.Close()
	if keyResp.StatusCode != http.StatusOK {
		t.Fatalf("key discovery status=%d body=%s", keyResp.StatusCode, string(keyBytes))
	}
	if gotKeyID := keyResp.Header.Get("X-Malibu-EHBP-Key-ID"); gotKeyID != keyID {
		t.Fatalf("X-Malibu-EHBP-Key-ID=%q want %q", gotKeyID, keyID)
	}
	clientID, err := ehbp.UnmarshalPublicConfig(keyBytes)
	if err != nil {
		t.Fatalf("unmarshal discovered public key: %v", err)
	}

	plainReq := []byte(`{"model":"` + modelID + `","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"ehbp-golden-secret"}]}`)

	// 3. Missing X-Malibu-EHBP-Key-ID must fail with 422 urn:ietf:params:ehbp:error:key-config.
	missingKeyReq, _ := http.NewRequest(http.MethodPost, s.gatewayBaseURL+"/v1/chat/completions", bytes.NewReader(plainReq))
	missingKeyReq.Header.Set("Authorization", "Bearer "+s.apiKey)
	missingKeyReq.Header.Set("Content-Type", "application/json")
	missingKeyReq.Header.Set("X-Malibu-Model", modelID)
	missingKeyReq.Header.Set("X-Malibu-EHBP-Family", "chat_completions")
	if _, err := clientID.EncryptRequestWithContext(missingKeyReq); err != nil {
		t.Fatalf("encrypt missing-key request: %v", err)
	}
	missingResp, err := http.DefaultClient.Do(missingKeyReq)
	if err != nil {
		t.Fatalf("POST missing key_id: %v", err)
	}
	missingBody, _ := io.ReadAll(missingResp.Body)
	missingResp.Body.Close()
	if missingResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("missing key_id status=%d want 422 body=%s", missingResp.StatusCode, string(missingBody))
	}
	if !strings.Contains(string(missingBody), ehbp.KeyConfigProblemType) {
		t.Fatalf("missing key_id body=%s want %s", string(missingBody), ehbp.KeyConfigProblemType)
	}

	// 3b. Pool-scoped EHBP request must fail closed with 400 ehbp_pool_unsupported.
	poolReq, _ := http.NewRequest(http.MethodPost, s.gatewayBaseURL+"/v1/chat/completions", bytes.NewReader(plainReq))
	poolReq.Header.Set("Authorization", "Bearer "+s.apiKey)
	poolReq.Header.Set("Content-Type", "application/json")
	poolReq.Header.Set("X-Malibu-Model", modelID)
	poolReq.Header.Set("X-Malibu-EHBP-Family", "chat_completions")
	poolReq.Header.Set("X-Malibu-EHBP-Key-ID", keyID)
	poolReq.Header.Set("X-MacProvider-Pool", "pool-test-1")
	if _, err := clientID.EncryptRequestWithContext(poolReq); err != nil {
		t.Fatalf("encrypt pool request: %v", err)
	}
	poolResp, err := http.DefaultClient.Do(poolReq)
	if err != nil {
		t.Fatalf("POST pool EHBP: %v", err)
	}
	poolBody, _ := io.ReadAll(poolResp.Body)
	poolResp.Body.Close()
	if poolResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(poolBody), "ehbp_pool_unsupported") {
		t.Fatalf("pool EHBP status=%d body=%s want 400 ehbp_pool_unsupported", poolResp.StatusCode, string(poolBody))
	}

	// 4. Valid encrypted EHBP request with X-Malibu-EHBP-Key-ID and X-Malibu-Max-Tokens=32
	// succeeds, decrypts cleanly, and clamps provider's inflated completion_tokens (999999 -> 32).
	encReq, _ := http.NewRequest(http.MethodPost, s.gatewayBaseURL+"/v1/chat/completions", bytes.NewReader(plainReq))
	encReq.Header.Set("Authorization", "Bearer "+s.apiKey)
	encReq.Header.Set("Content-Type", "application/json")
	encReq.Header.Set("X-Malibu-Model", modelID)
	encReq.Header.Set("X-Malibu-Max-Tokens", "32")
	encReq.Header.Set("X-Malibu-EHBP-Family", "chat_completions")
	encReq.Header.Set("X-Malibu-EHBP-Key-ID", keyID)
	reqCtx, err := clientID.EncryptRequestWithContext(encReq)
	if err != nil {
		t.Fatalf("encrypt request: %v", err)
	}
	resp, err := http.DefaultClient.Do(encReq)
	if err != nil {
		t.Fatalf("POST encrypted chat: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("encrypted chat status=%d body=%s", resp.StatusCode, string(raw))
	}
	if err := reqCtx.DecryptResponse(resp); err != nil {
		t.Fatalf("DecryptResponse: %v", err)
	}
	if decReader, ok := resp.Body.(*ehbp.DerivedStreamingDecryptReader); ok {
		decReader.SetRequireFinalFrame(true)
	}
	decBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read decrypted response (verifying authenticated EOF): %v", err)
	}
	if !strings.Contains(string(decBody), "ehbp-golden-reply") {
		t.Fatalf("unexpected decrypted response: %s", string(decBody))
	}

	// 5. Verify coordinator request_log clamped completion_tokens <= 32 and set exclusion flags.
	db, err := sql.Open("sqlite", s.coordinatorDB)
	if err != nil {
		t.Fatalf("open coordinator db: %v", err)
	}
	defer db.Close()
	var status, compTok, rewardsExcluded, posVerifExcluded int
	err = db.QueryRow(`SELECT status, COALESCE(completion_tokens, 0), rewards_excluded, positive_verification_excluded FROM request_log WHERE model = ? ORDER BY id DESC LIMIT 1`, modelID).
		Scan(&status, &compTok, &rewardsExcluded, &posVerifExcluded)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	if status != http.StatusOK || compTok != 32 || rewardsExcluded != 1 || posVerifExcluded != 1 {
		t.Fatalf("unexpected EHBP request_log row: status=%d completion_tokens=%d (want 32) rewards_excluded=%d positive_verification_excluded=%d", status, compTok, rewardsExcluded, posVerifExcluded)
	}
}

func runEHBPTestWSProvider(
	t *testing.T,
	ctx context.Context,
	coordProvURL, providerToken, providerID, modelID string,
	ehbpID *ehbp.Identity,
	pubCfg []byte,
	keyID string,
) {
	t.Helper()
	wsURL := strings.Replace(coordProvURL, "http://", "ws://", 1) + "/ws/provider"
	dialer := ws.Dialer{
		Header: ws.HandshakeHeaderHTTP(http.Header{
			"Authorization": []string{"Bearer " + providerToken},
		}),
	}
	conn, _, _, err := dialer.Dial(ctx, wsURL)
	if err != nil {
		t.Errorf("ehbp ws dial: %v", err)
		return
	}
	defer conn.Close()

	hello := map[string]any{
		"type":                    "hello",
		"version":                 1,
		"tier":                    1,
		"provider_id":             providerID,
		"hostname":                "ehbp-golden-provider",
		"model_id":                modelID,
		"model_params_b":          3.0,
		"ram_gb":                  16,
		"max_context_tokens":      8192,
		"max_concurrency":         2,
		"throughput_tps_estimate": 20.0,
		"binary_version":          "1.9.0-ehbp",
		"ehbp_key_config":         base64.StdEncoding.EncodeToString(pubCfg),
		"ehbp_key_id":             keyID,
	}
	if err := writeJSONFrame(conn, hello); err != nil {
		t.Errorf("ehbp hello write: %v", err)
		return
	}
	if _, _, err := wsutil.ReadServerData(conn); err != nil {
		t.Errorf("ehbp hello_ack read: %v", err)
		return
	}

	hbTick := time.NewTicker(400 * time.Millisecond)
	defer hbTick.Stop()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			frame, _, err := wsutil.ReadServerData(conn)
			if err != nil {
				return
			}
			var msg struct {
				Type         string `json:"type"`
				RequestID    string `json:"request_id"`
				Body         string `json:"body"`
				BodyEncoding string `json:"body_encoding"`
			}
			if json.Unmarshal(frame, &msg) != nil || msg.Type != "inference_request" {
				continue
			}
			if msg.BodyEncoding != "ehbp-v1" {
				continue
			}
			parts := strings.SplitN(msg.Body, ":", 4)
			if len(parts) != 4 || parts[0] != "ehbp1" {
				continue
			}
			encBody, err := base64.StdEncoding.DecodeString(parts[3])
			if err != nil {
				continue
			}
			fakeReq, _ := http.NewRequest(http.MethodPost, "http://local/v1/chat/completions", bytes.NewReader(encBody))
			fakeReq.Header.Set(ehbp.EncapsulatedKeyHeader, parts[1])
			respCtx, err := ehbpID.DecryptRequestWithContext(fakeReq)
			if err != nil {
				continue
			}
			_, _ = io.ReadAll(fakeReq.Body)

			rec := httptest.NewRecorder()
			ew, err := ehbpID.SetupDerivedResponseEncryption(rec, respCtx)
			if err != nil {
				continue
			}
			replyPlain := []byte(`{"id":"chatcmpl-ehbp-golden","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ehbp-golden-reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18}}`)
			_, _ = ew.Write(replyPlain)
			_ = ew.Finish()
			nonceHex := rec.Header().Get(ehbp.ResponseNonceHeader)

			_ = writeJSONFrame(conn, map[string]any{
				"type":       "inference_response_chunk",
				"request_id": msg.RequestID,
				"seq":        0,
				"data":       fmt.Sprintf("ehbp1:%s:%s", nonceHex, base64.StdEncoding.EncodeToString(rec.Body.Bytes())),
			})
			_ = writeJSONFrame(conn, map[string]any{
				"type":       "inference_response_end",
				"request_id": msg.RequestID,
				"status":     "complete",
				// Deliberately report inflated completion_tokens to prove coordinator clamping.
				"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 999999},
			})
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-readDone:
			return
		case <-hbTick.C:
			_ = writeJSONFrame(conn, map[string]any{
				"type":                       "heartbeat",
				"status":                     "ready",
				"model_id":                   modelID,
				"model_params_b":             3.0,
				"ram_gb":                     16,
				"max_context_tokens":         8192,
				"max_concurrency":            2,
				"slots_free":                 2,
				"slots_total":                2,
				"throughput_tps_estimate":    20.0,
				"requests_served_since_last": 0,
				"avg_latency_ms_since_last":  0.0,
				"throughput_tps_since_last":  0.0,
				"ehbp_key_config":            base64.StdEncoding.EncodeToString(pubCfg),
				"ehbp_key_id":                keyID,
			})
		}
	}
}
