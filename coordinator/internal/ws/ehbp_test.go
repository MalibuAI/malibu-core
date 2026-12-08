package ws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-ehbp"
	"github.com/rs/zerolog"
)

func TestParseAndAcceptEHBPKeyOnHelloAndHeartbeat(t *testing.T) {
	id1, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	cfg1, err := id1.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	fp1 := ehbp.ConfigFingerprint(cfg1)

	id2, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity 2: %v", err)
	}
	cfg2, err := id2.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig 2: %v", err)
	}
	fp2 := ehbp.ConfigFingerprint(cfg2)

	helloPayload, err := json.Marshal(map[string]any{
		"type":                    "hello",
		"version":                 1,
		"tier":                    1,
		"provider_id":             "provider-ehbp-1",
		"hostname":                "host.local",
		"model_id":                "model-a",
		"model_params_b":          7,
		"ram_gb":                  16,
		"max_context_tokens":      4096,
		"max_concurrency":         1,
		"throughput_tps_estimate": 10,
		"binary_version":          "0.0.0-fixture",
		"ehbp_key_config":         base64.StdEncoding.EncodeToString(cfg1),
		"ehbp_key_id":             fp1,
	})
	if err != nil {
		t.Fatalf("marshal hello: %v", err)
	}
	hello, badField, err := ParseHello(helloPayload)
	if err != nil {
		t.Fatalf("ParseHello (%s): %v", badField, err)
	}
	if hello.EHBPKeyID != fp1 || hello.EHBPKeyConfigB64 != base64.StdEncoding.EncodeToString(cfg1) {
		t.Fatalf("unexpected hello EHBP fields: %#v", hello)
	}

	reg := pool.NewRegistry(nil)
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	clock := time.Unix(1_800_000_000, 0).UTC()
	p := pool.Provider{
		ProviderID: "provider-ehbp-1", AssignedID: "session-ehbp-1", Hostname: "host.local",
		ModelID: "model-a", ModelParamsB: 7, RAMGB: 16, MaxContextTokens: 4096, MaxConcurrency: 1,
		SlotsFree: 1, SlotsTotal: 1, Tier: pool.TierPinned, State: pool.StateReady,
		InferencePath: pool.InferencePathWSTunneled,
	}
	reg.RegisterAt(&p, serverConn, clock)

	s := &Server{pool: reg, log: zerolog.Nop(), now: func() time.Time { return clock }}
	s.acceptEHBPKey(p.ProviderID, p.AssignedID, hello.EHBPKeyConfigB64, hello.EHBPKeyID)

	got, ok, mismatch := reg.ResolveEHBPProvider("model-a", fp1)
	if !ok || mismatch || got.ProviderID != p.ProviderID {
		t.Fatalf("ResolveEHBPProvider initial = ok:%v mismatch:%v p:%q", ok, mismatch, got.ProviderID)
	}

	// Mismatched claimed fingerprint must not overwrite the valid key.
	hbBadPayload, _ := json.Marshal(map[string]any{
		"type":                       "heartbeat",
		"status":                     "ready",
		"model_id":                   "model-a",
		"model_params_b":             7,
		"ram_gb":                     16,
		"max_context_tokens":         4096,
		"max_concurrency":            1,
		"slots_free":                 1,
		"slots_total":                1,
		"throughput_tps_estimate":    10,
		"requests_served_since_last": 0,
		"avg_latency_ms_since_last":  1,
		"throughput_tps_since_last":  1,
		"ehbp_key_config":            base64.StdEncoding.EncodeToString(cfg2),
		"ehbp_key_id":                "deadbeefdeadbeef",
	})
	s.acceptHeartbeatEHBPKey(p.ProviderID, p.AssignedID, hbBadPayload)
	gotAfterBad, ok, _ := reg.ResolveEHBPProvider("model-a", fp1)
	if !ok || gotAfterBad.EHBPKeyID != fp1 {
		t.Fatalf("invalid heartbeat mutated EHBP key: %#v ok=%v", gotAfterBad.EHBPKeyID, ok)
	}

	// Valid rotated heartbeat updates key cleanly.
	hbGoodPayload, _ := json.Marshal(map[string]any{
		"type":                       "heartbeat",
		"status":                     "ready",
		"model_id":                   "model-a",
		"model_params_b":             7,
		"ram_gb":                     16,
		"max_context_tokens":         4096,
		"max_concurrency":            1,
		"slots_free":                 1,
		"slots_total":                1,
		"throughput_tps_estimate":    10,
		"requests_served_since_last": 0,
		"avg_latency_ms_since_last":  1,
		"throughput_tps_since_last":  1,
		"ehbp_key_config":            base64.StdEncoding.EncodeToString(cfg2),
		"ehbp_key_id":                fp2,
	})
	s.acceptHeartbeatEHBPKey(p.ProviderID, p.AssignedID, hbGoodPayload)
	gotRotated, ok, mismatch := reg.ResolveEHBPProvider("model-a", fp2)
	if !ok || mismatch || gotRotated.EHBPKeyID != fp2 {
		t.Fatalf("ResolveEHBPProvider after rotation = ok:%v mismatch:%v key:%q", ok, mismatch, gotRotated.EHBPKeyID)
	}
	_, oldOK, oldMismatch := reg.ResolveEHBPProvider("model-a", fp1)
	if oldOK || !oldMismatch {
		t.Fatalf("expected old key lookup mismatch=true ok=false, got ok=%v mismatch=%v", oldOK, oldMismatch)
	}
}

func TestDispatchEHBPInferenceSetsBodyEncodingAndStripsCacheMetadata(t *testing.T) {
	ctx := WithEHBPEncoding(ContextWithConversationCacheOnlyKey(context.Background(), "conv:should-be-stripped"))
	if !IsEHBPEncoding(ctx) {
		t.Fatal("expected IsEHBPEncoding(ctx) == true")
	}
	ps := &providerSession{}
	provider := pool.Provider{ProviderID: "p1", AssignedID: "s1", ServedModelID: "model-a"}
	raw, err := ps.sealInferenceRequestFrameWithEncoding(
		provider,
		"req-ehbp-1",
		[]byte("ehbp1:abc:chat_completions:def"),
		true,
		nil,
		ConversationKeyFromContext(ctx),
		ConversationCacheOnlyFromContext(ctx),
		nil,
		nil,
		nil,
		ehbpBodyEncodingV1,
		nil,
	)
	if err != nil {
		t.Fatalf("sealInferenceRequestFrameWithEncoding: %v", err)
	}
	var wire InferenceRequest
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal InferenceRequest: %v", err)
	}
	if wire.BodyEncoding != ehbpBodyEncodingV1 {
		t.Fatalf("BodyEncoding = %q, want %q", wire.BodyEncoding, ehbpBodyEncodingV1)
	}
	if wire.ConversationKey != "" || wire.ConversationCacheOnly || wire.FleetCache != nil {
		t.Fatalf("expected cache metadata stripped, got key=%q cacheOnly=%v fleet=%#v", wire.ConversationKey, wire.ConversationCacheOnly, wire.FleetCache)
	}
}
