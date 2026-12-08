package buyer_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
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
	clock := time.Unix(1_800_000_000, 0).UTC()
	snapshotID, err := store.InsertConfigSnapshot(context.Background(), rewardsCfg, clock)
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}

	pub, _, err := ed25519.GenerateKey(nil)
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
			nonceHex := rec.Header().Get(ehbp.ResponseNonceHeader)
			ch := make(chan providerws.InferenceResponseChunk, 1)
			ch <- providerws.InferenceResponseChunk{
				Type: "inference_response_chunk", RequestID: requestID, Seq: 0,
				Data: "ehbp1:" + nonceHex + ":" + base64.StdEncoding.EncodeToString(rec.Body.Bytes()),
			}
			close(ch)
			done := make(chan providerws.InferenceResponseEnd, 1)
			done <- providerws.InferenceResponseEnd{
				Type: "inference_response_end", RequestID: requestID, Status: "complete",
				Usage: json.RawMessage(`{"prompt_tokens":5,"completion_tokens":2}`),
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
	if gotMeta == nil {
		t.Fatal("expected non-nil SettlementReceiptMetadata passed to settlementRelay")
	}
	if gotMeta.RouteSnapshotDigest == "" || gotMeta.PromptHash == "" {
		t.Fatalf("expected populated route snapshot digest and prompt hash, got %+v", gotMeta)
	}
	var basis string
	if err := reqLog.DB().QueryRow(`SELECT prompt_hash_basis FROM settlement_route_snapshots WHERE request_id = ?`, gotMeta.RequestID).Scan(&basis); err != nil {
		t.Fatalf("query settlement_route_snapshots: %v", err)
	}
	if basis != billing.PromptHashBasisEHBPCiphertextV1 {
		t.Fatalf("prompt_hash_basis = %q, want %q", basis, billing.PromptHashBasisEHBPCiphertextV1)
	}
}
