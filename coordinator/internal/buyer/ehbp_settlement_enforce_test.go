package buyer_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/tier2"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
	"github.com/augstar/macprovider-ehbp"
	"github.com/rs/zerolog"
)

func signEHBPNormalDoneReceipt(t *testing.T, key ed25519.PrivateKey, meta *providerws.SettlementReceiptMetadata, content string, promptTokens, completionTokens, terminalTS int64) string {
	t.Helper()
	delivered := billing.SettlementDeliveredOutputBytes(content)
	outputHash, _, err := billing.SettlementOutput{
		Content:               content,
		Available:             true,
		OutputPrefixStartByte: meta.OutputPrefixStartByte,
		OutputPrefixEndByte:   meta.OutputPrefixStartByte + delivered,
		TerminalState:         billing.TerminalStateNormalDone,
	}.Digest()
	if err != nil {
		t.Fatalf("output digest: %v", err)
	}
	tuple := map[string]any{
		"account_scope":                 meta.AccountScope,
		"attempt_n":                     meta.AttemptN,
		"catalog_body_digest":           meta.CatalogBodyDigest,
		"catalog_id":                    meta.CatalogID,
		"expected_catalog_model_hash":   meta.ExpectedCatalogModelHash,
		"issued_at_unix_ms":             terminalTS,
		"model_hash":                    meta.ExpectedCatalogModelHash,
		"model_id":                      meta.ModelID,
		"output_hash":                   outputHash,
		"output_prefix_end_byte":        meta.OutputPrefixStartByte + delivered,
		"output_prefix_start_byte":      meta.OutputPrefixStartByte,
		"prompt_hash":                   meta.PromptHash,
		"provider_id":                   meta.ProviderID,
		"provider_receipt_key_id":       meta.ProviderReceiptKeyID,
		"receipt_version":               "4",
		"request_id":                    meta.RequestID,
		"route_snapshot_digest":         meta.RouteSnapshotDigest,
		"route_snapshot_mode":           meta.RouteSnapshotMode,
		"route_snapshot_policy_version": meta.RouteSnapshotPolicyVersion,
		"signature_key_alg":             "Ed25519",
		"terminal_state":                billing.TerminalStateNormalDone,
		"terminal_state_ts_unix_ms":     terminalTS,
		"usage": map[string]any{
			"billable_input_tokens":  promptTokens,
			"billable_output_tokens": completionTokens,
			"delivered_output_bytes": delivered,
			"observed_input_tokens":  promptTokens,
			"observed_output_tokens": completionTokens,
		},
	}
	_, canonical, err := billing.CanonicalSHA256Hex(tuple)
	if err != nil {
		t.Fatalf("canonical tuple: %v", err)
	}
	return base64.StdEncoding.EncodeToString(canonical) + "." + base64.StdEncoding.EncodeToString(ed25519.Sign(key, canonical))
}

func TestBuyerEHBPSettlementRouteSnapshotEnforceMode(t *testing.T) {
	const modelID = "malibu/ehbp-enforce-test"
	rawCat, catPubkey := routeSnapshotCatalogFixtureForModel(t, "cat-ehbp-enforce", modelID, time.Now().UTC().Add(time.Hour))
	if err := tier2.Configure(config.Tier2Config{
		ObserveEnabled:      true,
		CatalogPath:         writeRouteSnapshotCatalog(t, rawCat),
		CatalogPublicKey:    catPubkey,
		RequireHashVerified: true,
	}, zerolog.Nop()); err != nil {
		t.Fatalf("tier2.Configure: %v", err)
	}
	reqLog, _ := openBuyerRequestLog(t)
	t.Cleanup(func() { _ = reqLog.Close() })
	store, err := billing.NewStore(reqLog.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	setSettlementModeForTest(store, billing.RouteSnapshotModeEnforce)
	rewardsCfg := config.Default().Rewards
	clock := time.Now().UTC().Truncate(time.Second)
	snapshotID, err := store.InsertConfigSnapshot(context.Background(), rewardsCfg, clock)
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	serverID, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	cfgBytes, _ := serverID.MarshalConfig()
	fp := ehbp.ConfigFingerprint(cfgBytes)

	reg := pool.NewRegistry(nil)
	registerSettlementWSProviderForModel(reg, "p-ehbp-enforce", "s-ehbp-enforce", modelID, 20, pub, nil)
	if setOK, setErr := reg.SetEHBPKey("p-ehbp-enforce", "s-ehbp-enforce", base64.StdEncoding.EncodeToString(cfgBytes), fp); setErr != nil || !setOK {
		t.Fatalf("SetEHBPKey: ok=%v err=%v", setOK, setErr)
	}

	var gotMeta *providerws.SettlementReceiptMetadata
	srv := buyer.NewServer(
		reg,
		zerolog.Nop(),
		clock,
		buyer.WithGatewayServiceToken("gw-secret"),
		buyer.WithRequestLog(reqLog),
		buyer.WithBilling(store, rewardsCfg),
		buyer.WithBillingSnapshotID(snapshotID),
		buyer.WithRelay(func(context.Context, pool.Provider, string, []byte, bool) (*providerws.RelayStream, error) {
			t.Fatal("expected settlementRelay to be called for receipt-keyed EHBP provider")
			return nil, nil
		}, 5*time.Second),
		buyer.WithSettlementRelay(func(ctx context.Context, provider pool.Provider, requestID string, body []byte, stream bool, meta *providerws.SettlementReceiptMetadata) (*providerws.RelayStream, error) {
			gotMeta = meta
			wireStr := string(body)
			rest := strings.TrimPrefix(wireStr, "ehbp1:")
			parts := strings.SplitN(rest, ":", 3)
			encRaw, _ := base64.StdEncoding.DecodeString(parts[2])
			fakeReq, _ := http.NewRequest(http.MethodPost, "http://provider.local/v1/chat/completions", bytes.NewReader(encRaw))
			fakeReq.Header.Set(ehbp.EncapsulatedKeyHeader, parts[0])
			_, respCtx, decErr := serverID.DecryptFullRequestBody(fakeReq, 1<<20)
			if decErr != nil {
				return nil, decErr
			}
			rec := httptest.NewRecorder()
			ew, err := serverID.SetupDerivedResponseEncryption(rec, respCtx)
			if err != nil {
				return nil, err
			}
			ew.WriteHeader(http.StatusOK)
			_, _ = ew.Write([]byte(`{"id":"chatcmpl-enforce","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`))
			_ = ew.Finish()
			sealedBytes := rec.Body.Bytes()
			sum := sha256.Sum256(sealedBytes)
			ehbpOutputContent := "ehbp-output-sha256:" + hex.EncodeToString(sum[:])
			terminalTS := clock.UnixMilli()
			receipt := signEHBPNormalDoneReceipt(t, priv, meta, ehbpOutputContent, 5, 2, terminalTS)
			nonceHex := rec.Header().Get(ehbp.ResponseNonceHeader)
			ch := make(chan providerws.InferenceResponseChunk, 1)
			ch <- providerws.InferenceResponseChunk{
				Type: "inference_response_chunk", RequestID: requestID, Seq: 0,
				Data: "ehbp1:" + nonceHex + ":" + base64.StdEncoding.EncodeToString(sealedBytes),
			}
			close(ch)
			done := make(chan providerws.InferenceResponseEnd, 1)
			done <- providerws.InferenceResponseEnd{
				Type: "inference_response_end", RequestID: requestID, Status: "complete",
				Usage:                 json.RawMessage(`{"prompt_tokens":5,"completion_tokens":2}`),
				Receipt:               receipt,
				TerminalStateTSUnixMS: terminalTS,
			}
			close(done)
			return &providerws.RelayStream{RequestID: requestID, Chunks: ch, Done: done, Errors: make(chan error, 1)}, nil
		}),
	)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	transport, err := ehbp.NewTransportWithConfig(ts.URL, cfgBytes)
	if err != nil {
		t.Fatalf("NewTransportWithConfig: %v", err)
	}
	client := &http.Client{Transport: transport}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"malibu/ehbp-enforce-test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("X-MacProvider-Account", "acct-enforce")
	req.Header.Set("X-Malibu-Model", modelID)
	req.Header.Set("X-Malibu-EHBP-Key-ID", fp)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("EHBP enforce post failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 in enforce mode, got %d: %s", resp.StatusCode, string(body))
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read EHBP response body: %v", err)
	}
	if gotMeta == nil {
		t.Fatal("expected non-nil SettlementReceiptMetadata passed to settlementRelay")
	}
	var basis string
	if err := reqLog.DB().QueryRow(`SELECT prompt_hash_basis FROM settlement_route_snapshots WHERE request_id = ?`, gotMeta.RequestID).Scan(&basis); err != nil {
		t.Fatalf("query settlement_route_snapshots: %v", err)
	}
	if basis != billing.PromptHashBasisEHBPCiphertextV1 {
		t.Fatalf("prompt_hash_basis = %q, want %q", basis, billing.PromptHashBasisEHBPCiphertextV1)
	}
	var verdict, reason string
	if err := reqLog.DB().QueryRow(`SELECT settlement_outcome, reason FROM settlement_receipt_verdicts WHERE request_id = ?`, gotMeta.RequestID).Scan(&verdict, &reason); err != nil {
		t.Fatalf("query settlement_receipt_verdicts: %v", err)
	}
	if verdict != "verified" {
		t.Fatalf("honest EHBP receipt settlement_outcome = %q (reason=%q), want %q", verdict, reason, "verified")
	}
}

func TestBuyerEHBPCancelConservativeSettlementWithLateFrame(t *testing.T) {
	const modelID = "malibu/ehbp-cancel-test"
	rawCat, catPubkey := routeSnapshotCatalogFixtureForModel(t, "cat-ehbp-cancel", modelID, time.Now().UTC().Add(time.Hour))
	if err := tier2.Configure(config.Tier2Config{
		ObserveEnabled:      true,
		CatalogPath:         writeRouteSnapshotCatalog(t, rawCat),
		CatalogPublicKey:    catPubkey,
		RequireHashVerified: true,
	}, zerolog.Nop()); err != nil {
		t.Fatalf("tier2.Configure: %v", err)
	}
	reqLog, _ := openBuyerRequestLog(t)
	t.Cleanup(func() { _ = reqLog.Close() })
	store, err := billing.NewStore(reqLog.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	setSettlementModeForTest(store, billing.RouteSnapshotModeEnforce)
	rewardsCfg := config.Default().Rewards
	clock := time.Now().UTC().Truncate(time.Second)
	snapshotID, err := store.InsertConfigSnapshot(context.Background(), rewardsCfg, clock)
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	serverID, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	cfgBytes, _ := serverID.MarshalConfig()
	fp := ehbp.ConfigFingerprint(cfgBytes)

	reg := pool.NewRegistry(nil)
	registerSettlementWSProviderForModel(reg, "p-ehbp-cancel", "s-ehbp-cancel", modelID, 20, pub, nil)
	if setOK, setErr := reg.SetEHBPKey("p-ehbp-cancel", "s-ehbp-cancel", base64.StdEncoding.EncodeToString(cfgBytes), fp); setErr != nil || !setOK {
		t.Fatalf("SetEHBPKey: ok=%v err=%v", setOK, setErr)
	}

	var gotMeta *providerws.SettlementReceiptMetadata
	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	srv := buyer.NewServer(
		reg,
		zerolog.Nop(),
		clock,
		buyer.WithGatewayServiceToken("gw-secret"),
		buyer.WithRequestLog(reqLog),
		buyer.WithBilling(store, rewardsCfg),
		buyer.WithBillingSnapshotID(snapshotID),
		buyer.WithRelay(func(context.Context, pool.Provider, string, []byte, bool) (*providerws.RelayStream, error) {
			t.Fatal("expected settlementRelay to be called")
			return nil, nil
		}, 5*time.Second),
		buyer.WithSettlementRelay(func(ctx context.Context, provider pool.Provider, requestID string, body []byte, stream bool, meta *providerws.SettlementReceiptMetadata) (*providerws.RelayStream, error) {
			gotMeta = meta
			wireStr := string(body)
			rest := strings.TrimPrefix(wireStr, "ehbp1:")
			parts := strings.SplitN(rest, ":", 3)
			encRaw, _ := base64.StdEncoding.DecodeString(parts[2])
			fakeReq, _ := http.NewRequest(http.MethodPost, "http://provider.local/v1/chat/completions", bytes.NewReader(encRaw))
			fakeReq.Header.Set(ehbp.EncapsulatedKeyHeader, parts[0])
			_, respCtx, decErr := serverID.DecryptFullRequestBody(fakeReq, 1<<20)
			if decErr != nil {
				return nil, decErr
			}
			rec := httptest.NewRecorder()
			ew, err := serverID.SetupDerivedResponseEncryption(rec, respCtx)
			if err != nil {
				return nil, err
			}
			ew.WriteHeader(http.StatusOK)
			_, _ = ew.Write([]byte(`data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n"))
			ew.Flush()
			frame0 := append([]byte(nil), rec.Body.Bytes()...)
			nonceHex := rec.Header().Get(ehbp.ResponseNonceHeader)

			ch := make(chan providerws.InferenceResponseChunk, 2)
			done := make(chan providerws.InferenceResponseEnd)
			errs := make(chan error, 1)
			cancelTerm := make(chan providerws.InferenceResponseEnd, 1)
			// Simulate an in-flight late frame hashed by the provider + inflated usage (999 tokens).
			lateSum := sha256.Sum256(append(frame0, []byte("in-flight-frame-1")...))
			lateReceipt := buyerCancelReceipt(t, priv, meta, "ehbp-output-sha256:"+hex.EncodeToString(lateSum[:]), 10, 999, clock.UnixMilli())
			cancelTerm <- providerws.InferenceResponseEnd{
				Type: "inference_response_end", RequestID: requestID, Status: "cancelled",
				Usage:                 json.RawMessage(`{"prompt_tokens":10,"completion_tokens":999}`),
				Receipt:               lateReceipt,
				TerminalStateTSUnixMS: clock.UnixMilli(),
			}
			close(cancelTerm)
			ch <- providerws.InferenceResponseChunk{
				Type: "inference_response_chunk", RequestID: requestID, Seq: 0,
				Data: "ehbp1:" + nonceHex + ":" + base64.StdEncoding.EncodeToString(frame0),
			}
			go func() {
				time.Sleep(50 * time.Millisecond)
				cancelReq()
			}()
			return &providerws.RelayStream{
				RequestID:      requestID,
				Chunks:         ch,
				Done:           done,
				Errors:         errs,
				CancelTerminal: cancelTerm,
			}, nil
		}),
	)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"malibu/ehbp-cancel-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("X-MacProvider-Account", "acct-cancel")
	req.Header.Set("X-Malibu-Model", modelID)
	req.Header.Set("X-Malibu-EHBP-Key-ID", fp)
	req.Header.Set("X-Malibu-Stream", "true")
	if _, err := serverID.EncryptRequestWithContext(req); err != nil {
		t.Fatalf("EncryptRequestWithContext: %v", err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if gotMeta == nil {
		t.Fatalf("expected settlementRelay to be invoked; got HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var completionTokens int64
	if err := reqLog.DB().QueryRow(`SELECT COALESCE(completion_tokens, 0) FROM request_log WHERE request_id = ?`, gotMeta.RequestID).Scan(&completionTokens); err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	var outcome string
	_ = reqLog.DB().QueryRow(`SELECT settlement_outcome FROM settlement_receipt_verdicts WHERE request_id = ?`, gotMeta.RequestID).Scan(&outcome)
	if outcome == "quarantined" {
		t.Fatalf("late in-flight frame on EHBP buyer cancel must not quarantine honest provider (outcome=%q)", outcome)
	}
	// Inflated 999 tokens must be clamped to delivered ciphertext estimate (estCompFromRelayed < 100).
	if completionTokens >= 100 {
		t.Fatalf("expected conservative cancel completion_tokens < 100 (clamped to delivered bytes), got %d", completionTokens)
	}
}
