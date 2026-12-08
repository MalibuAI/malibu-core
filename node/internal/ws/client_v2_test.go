package ws

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/MalibuAI/malibu-core/node/internal/backend/llamaserver"
	"github.com/MalibuAI/malibu-core/node/internal/jcs"
)

func TestClientAuthV2PillarBRekeyAndEd25519Receipt(t *testing.T) {
	receiptPub, receiptPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey(receipt): %v", err)
	}
	identityPub, identityPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey(identity): %v", err)
	}
	receiptKeyID, err := ReceiptKeyID(receiptPub)
	if err != nil {
		t.Fatalf("ReceiptKeyID: %v", err)
	}
	modelHash := strings.Repeat("a", 64)

	var (
		mu             sync.Mutex
		gotInitial     map[string]any
		gotHeartbeat   Heartbeat
		gotChunks      []string
		gotEnd         InferenceResponseEnd
		rekeyCommitted bool
	)
	doneCh := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := gobwas.UpgradeHTTP(r, w)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()

		// 1. Read auth_request initial.
		initRaw, err := wsutil.ReadClientText(conn)
		if err != nil {
			t.Errorf("read initial: %v", err)
			return
		}
		var initial map[string]any
		if err := json.Unmarshal(initRaw, &initial); err != nil {
			t.Errorf("unmarshal initial: %v", err)
			return
		}
		mu.Lock()
		gotInitial = initial
		mu.Unlock()

		// 2. Send auth_challenge.
		coordPriv, coordPub, err := newX25519Keypair()
		if err != nil {
			t.Errorf("coord keypair: %v", err)
			return
		}
		coordPubB64 := base64.RawURLEncoding.EncodeToString(coordPub)
		challengeRaw, _ := json.Marshal(AuthChallenge{
			Type:                     "auth_challenge",
			Version:                  2,
			AuthAttemptID:            "att-1",
			AssignedID:               "sess-v2-1",
			CoordinatorECDHPublicKey: coordPubB64,
			SelectedAEADSuite:        pillarBAEADA256GCM,
			SelectedAEAD:             pillarBAEADA256GCM,
			ExpiresAt:                time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
		})
		_ = wsutil.WriteServerText(conn, challengeRaw)

		// 3. Read auth_request proof and verify Ed25519 signature over canonical tuple.
		proofRaw, err := wsutil.ReadClientText(conn)
		if err != nil {
			t.Errorf("read proof: %v", err)
			return
		}
		var proof struct {
			Stage             string `json:"stage"`
			AuthAttemptID     string `json:"auth_attempt_id"`
			ProviderID        string `json:"provider_id"`
			IdentitySignature string `json:"identity_signature"`
			TranscriptSHA256  string `json:"identity_signature_transcript_sha256"`
		}
		if err := json.Unmarshal(proofRaw, &proof); err != nil {
			t.Errorf("unmarshal proof: %v", err)
			return
		}
		wantTranscript, _ := computeInitialTranscriptSHA256(initRaw)
		if proof.Stage != "proof" || proof.TranscriptSHA256 != wantTranscript {
			t.Errorf("unexpected proof stage=%q transcript=%q want=%q", proof.Stage, proof.TranscriptSHA256, wantTranscript)
			return
		}
		tuple, _ := jcs.CanonicalJSON(map[string]any{
			"auth_attempt_id":          "att-1",
			"provider_id":              "prov-nv-paid",
			"binary_version":           "0.2.0",
			"provider_ecdh_public_key": initial["provider_ecdh_public_key"],
			"transcript_sha256":        wantTranscript,
		})
		sig, err := base64.StdEncoding.DecodeString(proof.IdentitySignature)
		if err != nil || !ed25519.Verify(identityPub, tuple, sig) {
			t.Errorf("identity signature verification failed: %v", err)
			return
		}

		// 4. Derive coordinator-side Pillar B keys and send auth_response.
		provPub, provPubBytes, err := parseX25519PublicKey(initial["provider_ecdh_public_key"].(string))
		if err != nil {
			t.Errorf("parse provider ECDH pubkey: %v", err)
			return
		}
		shared, err := coordPriv.ECDH(provPub)
		if err != nil {
			t.Errorf("coord ECDH: %v", err)
			return
		}
		keys, err := derivePillarBKeysFromSharedSecret(shared, "prov-nv-paid", "sess-v2-1", provPubBytes, coordPub, pillarBAEADA256GCM)
		if err != nil {
			t.Errorf("derive keys: %v", err)
			return
		}
		respRaw, _ := json.Marshal(AuthResponse{
			Type:               "auth_response",
			Version:            2,
			Status:             "accepted",
			AssignedID:         "sess-v2-1",
			HeartbeatIntervalS: 1,
			AuthState:          "bearer_validated",
			Tier2Session: &AuthTier2Session{
				EncryptedLeg: AuthEncryptedLegSession{
					Enabled:                        true,
					Alg:                            pillarBAEADA256GCM,
					KID:                            keys.KeyID,
					ResponseChunkPlaintextEnvelope: true,
					InBandAEADRekeyV1:              true,
				},
			},
		})
		_ = wsutil.WriteServerText(conn, respRaw)

		// 5. Read state_update ready.
		stRaw, err := wsutil.ReadClientText(conn)
		if err != nil {
			t.Errorf("read state_update: %v", err)
			return
		}
		var st StateUpdate
		_ = json.Unmarshal(stRaw, &st)
		if st.Type != "state_update" || st.State != "ready" {
			t.Errorf("unexpected state_update: %+v", st)
			return
		}

		// 6. Test in-band AEAD rekey before inference.
		rekeyCoordPriv, rekeyCoordPub, _ := newX25519Keypair()
		rekeyCoordPubB64 := base64.RawURLEncoding.EncodeToString(rekeyCoordPub)
		rekeyReqRaw, _ := json.Marshal(AEADRekeyRequest{
			Type:                     "aead_rekey_request",
			Version:                  1,
			RekeyID:                  "rk-1",
			AssignedID:               "sess-v2-1",
			Reason:                   "test_rotate",
			OldKID:                   keys.KeyID,
			CoordinatorECDHPublicKey: rekeyCoordPubB64,
			SelectedAEAD:             pillarBAEADA256GCM,
			ExpiresAt:                time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
		})
		_ = wsutil.WriteServerText(conn, rekeyReqRaw)

		var rkResp AEADRekeyResponse
		for {
			msg, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				t.Errorf("read rekey response: %v", err)
				return
			}
			if op != gobwas.OpText {
				continue
			}
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(msg, &head)
			if head.Type == "heartbeat" {
				var hb Heartbeat
				_ = json.Unmarshal(msg, &hb)
				mu.Lock()
				gotHeartbeat = hb
				mu.Unlock()
				continue
			}
			if head.Type == "aead_rekey_response" {
				_ = json.Unmarshal(msg, &rkResp)
				break
			}
		}
		rkProvPub, rkProvPubBytes, err := parseX25519PublicKey(rkResp.ProviderECDHPublicKey)
		if err != nil {
			t.Errorf("parse rekey provider pubkey: %v", err)
			return
		}
		rkShared, err := rekeyCoordPriv.ECDH(rkProvPub)
		if err != nil {
			t.Errorf("rekey ECDH: %v", err)
			return
		}
		nextKeys, err := derivePillarBKeysFromSharedSecret(rkShared, "prov-nv-paid", "sess-v2-1", rkProvPubBytes, rekeyCoordPub, pillarBAEADA256GCM)
		if err != nil || nextKeys.KeyID != rkResp.NewKID {
			t.Errorf("rekey key mismatch: err=%v new=%q want=%q", err, nextKeys.KeyID, rkResp.NewKID)
			return
		}
		proofPayload, _ := json.Marshal(AEADRekeyProof{
			Type:                     "aead_rekey_proof",
			Version:                  1,
			RekeyID:                  "rk-1",
			ProviderID:               "prov-nv-paid",
			AssignedID:               "sess-v2-1",
			OldKID:                   keys.KeyID,
			NewKID:                   nextKeys.KeyID,
			ProviderECDHPublicKey:    rkResp.ProviderECDHPublicKey,
			CoordinatorECDHPublicKey: rekeyCoordPubB64,
			SelectedAEAD:             pillarBAEADA256GCM,
			ExpiresAt:                time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
		})
		commitAAD := aeadFrameAAD{Type: "aead_rekey_commit", Direction: "c2p", RequestID: "rk-1", ProviderID: "prov-nv-paid", AssignedID: "sess-v2-1", Seq: 0}
		commitEnc, _ := sealPillarBFrame(nextKeys.C2PKey, nextKeys.C2PNonceBase, nextKeys.KeyID, 0, commitAAD, proofPayload)
		commitRaw, _ := json.Marshal(AEADRekeyConfirmation{
			Type:       "aead_rekey_commit",
			Version:    1,
			RekeyID:    "rk-1",
			AssignedID: "sess-v2-1",
			OldKID:     keys.KeyID,
			NewKID:     nextKeys.KeyID,
			Encrypted:  true,
			Enc:        commitEnc,
		})
		_ = wsutil.WriteServerText(conn, commitRaw)

		for {
			msg, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				t.Errorf("read rekey committed: %v", err)
				return
			}
			if op != gobwas.OpText {
				continue
			}
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(msg, &head)
			if head.Type == "aead_rekey_committed" {
				var c AEADRekeyConfirmation
				_ = json.Unmarshal(msg, &c)
				opened, err := openPillarBFrame(nextKeys.P2CKey, nextKeys.P2CNonceBase, nextKeys.KeyID, 0, aeadFrameAAD{Type: "aead_rekey_committed", Direction: "p2c", RequestID: "rk-1", ProviderID: "prov-nv-paid", AssignedID: "sess-v2-1", Seq: 0}, c.Enc)
				if err != nil || string(opened) != string(proofPayload) {
					t.Errorf("rekey committed proof mismatch: err=%v", err)
					return
				}
				rekeyCommitted = true
				break
			}
		}
		keys = nextKeys
		p2cSeq := uint64(1)

		// 7. Send encrypted inference_request with settlement metadata under post-rekey keys (C2P seq=1).
		innerBody, _ := json.Marshal(map[string]any{
			"body": `{"model":"qwen2.5-32b","messages":[{"role":"user","content":"hi"}]}`,
		})
		infEnc, _ := sealPillarBFrame(keys.C2PKey, keys.C2PNonceBase, keys.KeyID, 1, aeadFrameAAD{
			Type: "inference_request", Direction: "c2p", RequestID: "req-paid-1", Stream: true, ProviderID: "prov-nv-paid", AssignedID: "sess-v2-1", Seq: 1,
		}, innerBody)
		infRaw, _ := json.Marshal(InferenceRequest{
			Type:      "inference_request",
			RequestID: "req-paid-1",
			Stream:    true,
			Encrypted: true,
			Enc:       &infEnc,
			Settlement: &SettlementReceiptMetadata{
				AccountScope:               "acct-buyer-1",
				RequestID:                  "req-paid-1",
				AttemptN:                   1,
				ProviderID:                 "prov-nv-paid",
				ProviderReceiptKeyID:       receiptKeyID,
				ModelID:                    "qwen2.5-32b",
				ExpectedCatalogModelHash:   modelHash,
				CatalogID:                  "cat-1",
				CatalogBodyDigest:          strings.Repeat("b", 64),
				RouteSnapshotDigest:        strings.Repeat("c", 64),
				RouteSnapshotPolicyVersion: "spec-022-route-snapshot-v1",
				RouteSnapshotMode:          "enforce",
				PromptHash:                 strings.Repeat("d", 64),
				OutputPrefixStartByte:      0,
				PendingDeadlineSeconds:     300,
			},
		})
		_ = wsutil.WriteServerText(conn, infRaw)

		for {
			msg, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				t.Errorf("read response: %v", err)
				return
			}
			if op != gobwas.OpText {
				continue
			}
			var env struct {
				Type      string           `json:"type"`
				RequestID string           `json:"request_id"`
				Encrypted bool             `json:"encrypted"`
				Enc       AEADEnvelopeBody `json:"enc"`
			}
			_ = json.Unmarshal(msg, &env)
			switch env.Type {
			case "heartbeat":
				var hb Heartbeat
				_ = json.Unmarshal(msg, &hb)
				mu.Lock()
				gotHeartbeat = hb
				mu.Unlock()
			case "inference_response_chunk":
				plain, err := openPillarBFrame(keys.P2CKey, keys.P2CNonceBase, keys.KeyID, p2cSeq, aeadFrameAAD{
					Type: "inference_response_chunk", Direction: "p2c", RequestID: "req-paid-1", Stream: true, ProviderID: "prov-nv-paid", AssignedID: "sess-v2-1", Seq: p2cSeq,
				}, env.Enc)
				if err != nil {
					t.Errorf("decrypt chunk: %v", err)
					return
				}
				p2cSeq++
				var ch struct {
					Data string `json:"data"`
				}
				_ = json.Unmarshal(plain, &ch)
				mu.Lock()
				gotChunks = append(gotChunks, ch.Data)
				mu.Unlock()
			case "inference_response_end":
				plain, err := openPillarBFrame(keys.P2CKey, keys.P2CNonceBase, keys.KeyID, p2cSeq, aeadFrameAAD{
					Type: "inference_response_end", Direction: "p2c", RequestID: "req-paid-1", Stream: true, ProviderID: "prov-nv-paid", AssignedID: "sess-v2-1", Seq: p2cSeq,
				}, env.Enc)
				if err != nil {
					t.Errorf("decrypt end: %v", err)
					return
				}
				p2cSeq++
				var end InferenceResponseEnd
				_ = json.Unmarshal(plain, &end)
				mu.Lock()
				gotEnd = end
				mu.Unlock()
				if gotHeartbeat.ModelHash != "" {
					close(doneCh)
					return
				}
			}
			mu.Lock()
			ready := gotEnd.RequestID != "" && gotHeartbeat.ModelHash != ""
			mu.Unlock()
			if ready {
				close(doneCh)
				return
			}
		}
	}))
	defer srv.Close()

	exec := &fakeExecutor{
		fn: func(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error) {
			_ = onChunk(llamaserver.StreamChunk{Data: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello!\"}}]}\n\n"})
			return &llamaserver.ChatResult{
				Content:      "Hello!",
				FinishReason: "stop",
				TPS:          112.4,
				Usage: llamaserver.Usage{
					PromptTokens:     18,
					CompletionTokens: 6,
					TotalTokens:      24,
				},
			}, nil
		},
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, err := NewClient(ClientConfig{
		WSURL:             wsURL,
		ProviderToken:     "tok-v2",
		UseAuthV2:         true,
		ReceiptKey:        receiptPriv,
		IdentityKey:       identityPriv,
		HeartbeatInterval: 80 * time.Millisecond,
		Logger:            log.New(io.Discard, "", 0),
		Hello: Hello{
			ProviderID:             "prov-nv-paid",
			Hostname:               "gpu-node-1",
			ModelID:                "qwen2.5-32b",
			ModelHash:              modelHash,
			ModelHashAlgorithm:     "macprovider.gguf-file.v1",
			RuntimeSource:          "llamacpp_loopback",
			ModelParamsB:           32.5,
			RAMGB:                  24,
			MaxContextTokens:       32768,
			MaxConcurrency:         4,
			BinaryVersion:          "0.2.0",
			CatalogReleaseID:       "rel-1",
			CatalogPolicyVersion:   "pol-1",
			CandidateCatalogSHA256: strings.Repeat("e", 64),
			CatalogSignerKeyID:     "signer-1",
			CandidateRowIdentity:   strings.Repeat("f", 64),
			HardwareSummary: &HardwareSummary{
				Chip:           "NVIDIA GeForce RTX 4090 24GB",
				HardwareVendor: "nvidia",
				GPUModel:       "NVIDIA GeForce RTX 4090",
				VRAMGB:         24,
				GPUCount:       1,
			},
		},
	}, exec)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.RunWithReconnect(ctx) }()

	select {
	case <-doneCh:
		cancel()
	case <-time.After(6 * time.Second):
		cancel()
		t.Fatal("timed out waiting for auth v2 / rekey / encrypted receipt exchange")
	}

	mu.Lock()
	defer mu.Unlock()
	if !rekeyCommitted {
		t.Fatal("in-band AEAD rekey was not completed")
	}
	if gotInitial["model_hash"] != modelHash || gotInitial["model_hash_algorithm"] != "macprovider.gguf-file.v1" {
		t.Fatalf("initial model_hash = (%v, %v)", gotInitial["model_hash"], gotInitial["model_hash_algorithm"])
	}
	if gotInitial["catalog_release_id"] != "rel-1" || gotInitial["catalog_row_identity"] != strings.Repeat("f", 64) {
		t.Fatalf("initial catalog metadata missing: %v", gotInitial)
	}
	if gotHeartbeat.ModelHash != modelHash || gotHeartbeat.ModelHashAlgorithm != "macprovider.gguf-file.v1" {
		t.Fatalf("heartbeat model_hash = (%q, %q)", gotHeartbeat.ModelHash, gotHeartbeat.ModelHashAlgorithm)
	}
	if len(gotChunks) != 2 {
		t.Fatalf("got %d decrypted chunks, want 2: %v", len(gotChunks), gotChunks)
	}
	if gotEnd.Receipt == "" || gotEnd.ReceiptPendingDeadlineSeconds != 300 || gotEnd.LateReceiptSettlement != "not_settled" {
		t.Fatalf("unexpected settlement end fields: %+v", gotEnd)
	}

	// Verify Ed25519 signature & canonical output_hash in the emitted receipt!
	parts := strings.Split(gotEnd.Receipt, ".")
	if len(parts) != 2 {
		t.Fatalf("malformed receipt %q", gotEnd.Receipt)
	}
	tupleBytes, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode tuple: %v", err)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if !ed25519.Verify(receiptPub, tupleBytes, sigBytes) {
		t.Fatal("Ed25519 receipt signature verification failed")
	}
	var tuple map[string]any
	if err := json.Unmarshal(tupleBytes, &tuple); err != nil {
		t.Fatalf("unmarshal tuple: %v", err)
	}
	wantOutputHash, _, _ := jcs.CanonicalSHA256Hex(map[string]any{
		"content":                  "Hello!",
		"finish_reason":            "stop",
		"output_prefix_start_byte": int64(0),
		"output_prefix_end_byte":   int64(len("Hello!")),
		"terminal_state":           "normal_done",
		"tool_calls":               nil,
	})
	if tuple["output_hash"] != wantOutputHash {
		t.Fatalf("tuple.output_hash = %v, want %v", tuple["output_hash"], wantOutputHash)
	}
	if tuple["receipt_version"] != "4" || tuple["signature_key_alg"] != "Ed25519" {
		t.Fatalf("unexpected receipt header fields: %v", tuple)
	}
	if gotHash := sha256.Sum256(receiptPub); tuple["provider_receipt_key_id"] != "ed25519-sha256:"+hex.EncodeToString(gotHash[:]) {
		t.Fatalf("provider_receipt_key_id = %v", tuple["provider_receipt_key_id"])
	}
}

func TestClientAuthV2BuyerCancelDeliveredPrefixReceipt(t *testing.T) {
	receiptPub, receiptPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey(receipt): %v", err)
	}
	receiptKeyID, err := ReceiptKeyID(receiptPub)
	if err != nil {
		t.Fatalf("ReceiptKeyID: %v", err)
	}
	modelHash := strings.Repeat("a", 64)

	var (
		mu     sync.Mutex
		gotEnd InferenceResponseEnd
	)
	doneCh := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := gobwas.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()

		initRaw, _ := wsutil.ReadClientText(conn)
		var initial map[string]any
		_ = json.Unmarshal(initRaw, &initial)
		coordPriv, coordPub, _ := newX25519Keypair()
		_ = wsutil.WriteServerText(conn, mustMarshalJSON(AuthChallenge{
			Type:                     "auth_challenge",
			Version:                  2,
			AuthAttemptID:            "att-c1",
			AssignedID:               "sess-c1",
			CoordinatorECDHPublicKey: base64.RawURLEncoding.EncodeToString(coordPub),
			SelectedAEADSuite:        pillarBAEADA256GCM,
			SelectedAEAD:             pillarBAEADA256GCM,
			ExpiresAt:                time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
		}))
		_, _ = wsutil.ReadClientText(conn)
		provPub, provPubBytes, _ := parseX25519PublicKey(initial["provider_ecdh_public_key"].(string))
		shared, _ := coordPriv.ECDH(provPub)
		keys, _ := derivePillarBKeysFromSharedSecret(shared, "prov-nv-cancel", "sess-c1", provPubBytes, coordPub, pillarBAEADA256GCM)
		_ = wsutil.WriteServerText(conn, mustMarshalJSON(AuthResponse{
			Type:               "auth_response",
			Version:            2,
			Status:             "accepted",
			AssignedID:         "sess-c1",
			HeartbeatIntervalS: 1,
			Tier2Session: &AuthTier2Session{
				EncryptedLeg: AuthEncryptedLegSession{Enabled: true, Alg: pillarBAEADA256GCM, KID: keys.KeyID, ResponseChunkPlaintextEnvelope: true},
			},
		}))
		_, _ = wsutil.ReadClientText(conn) // state_update

		innerBody, _ := json.Marshal(map[string]any{"body": `{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`})
		encReq, _ := sealPillarBFrame(keys.C2PKey, keys.C2PNonceBase, keys.KeyID, 0, aeadFrameAAD{
			Type: "inference_request", Direction: "c2p", RequestID: "req-cancel", Stream: true, ProviderID: "prov-nv-cancel", AssignedID: "sess-c1", Seq: 0,
		}, innerBody)
		_ = wsutil.WriteServerText(conn, mustMarshalJSON(InferenceRequest{
			Type: "inference_request", RequestID: "req-cancel", Stream: true, Encrypted: true, Enc: &encReq,
			Settlement: &SettlementReceiptMetadata{
				AccountScope: "acct-1", RequestID: "req-cancel", AttemptN: 0, ProviderID: "prov-nv-cancel", ProviderReceiptKeyID: receiptKeyID,
				ModelID: "qwen", ExpectedCatalogModelHash: modelHash, CatalogID: "cat-1", CatalogBodyDigest: strings.Repeat("b", 64),
				RouteSnapshotDigest: strings.Repeat("c", 64), RouteSnapshotPolicyVersion: "spec-022-route-snapshot-v1", RouteSnapshotMode: "enforce",
				PromptHash: strings.Repeat("d", 64), PendingDeadlineSeconds: 300,
			},
		}))

		p2cSeq := uint64(0)
		for {
			msg, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				return
			}
			if op != gobwas.OpText {
				continue
			}
			var env struct {
				Type      string           `json:"type"`
				Encrypted bool             `json:"encrypted"`
				Enc       AEADEnvelopeBody `json:"enc"`
			}
			_ = json.Unmarshal(msg, &env)
			switch env.Type {
			case "inference_response_chunk":
				_, _ = openPillarBFrame(keys.P2CKey, keys.P2CNonceBase, keys.KeyID, p2cSeq, aeadFrameAAD{
					Type: "inference_response_chunk", Direction: "p2c", RequestID: "req-cancel", Stream: true, ProviderID: "prov-nv-cancel", AssignedID: "sess-c1", Seq: p2cSeq,
				}, env.Enc)
				p2cSeq++
				// Cancel right after first 5-byte chunk is delivered!
				_ = wsutil.WriteServerText(conn, mustMarshalJSON(CancelRequest{
					Type: "cancel_request", RequestID: "req-cancel", Reason: "buyer_disconnected", DeliveredOutputBytes: 5,
				}))
			case "inference_response_end":
				plain, err := openPillarBFrame(keys.P2CKey, keys.P2CNonceBase, keys.KeyID, p2cSeq, aeadFrameAAD{
					Type: "inference_response_end", Direction: "p2c", RequestID: "req-cancel", Stream: true, ProviderID: "prov-nv-cancel", AssignedID: "sess-c1", Seq: p2cSeq,
				}, env.Enc)
				if err != nil {
					t.Errorf("decrypt end: %v", err)
					return
				}
				var end InferenceResponseEnd
				_ = json.Unmarshal(plain, &end)
				mu.Lock()
				gotEnd = end
				mu.Unlock()
				close(doneCh)
				return
			}
		}
	}))
	defer srv.Close()

	exec := &fakeExecutor{
		fn: func(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error) {
			_ = onChunk(llamaserver.StreamChunk{Data: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n"})
			<-ctx.Done()
			return &llamaserver.ChatResult{
				Content: "Hello world",
				Marks:   []llamaserver.DeliveredMark{{ContentBytes: 5, PromptTokens: 12, CompletionTokens: 3}},
			}, ctx.Err()
		},
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, err := NewClient(ClientConfig{
		WSURL: wsURL, ProviderToken: "tok", UseAuthV2: true, ReceiptKey: receiptPriv, Logger: log.New(io.Discard, "", 0),
		Hello: Hello{ProviderID: "prov-nv-cancel", Hostname: "gpu-node", ModelID: "qwen", ModelHash: modelHash, ModelHashAlgorithm: "macprovider.gguf-file.v1", RuntimeSource: "llamacpp_loopback", RAMGB: 24, MaxContextTokens: 8192, MaxConcurrency: 2, BinaryVersion: "0.2.0"},
	}, exec)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.RunWithReconnect(ctx) }()

	select {
	case <-doneCh:
		cancel()
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timeout")
	}
	mu.Lock()
	defer mu.Unlock()
	if gotEnd.Status != "cancelled" || gotEnd.Receipt == "" {
		t.Fatalf("expected cancelled end with receipt, got %+v", gotEnd)
	}
	parts := strings.Split(gotEnd.Receipt, ".")
	tupleRaw, _ := base64.StdEncoding.DecodeString(parts[0])
	sigRaw, _ := base64.StdEncoding.DecodeString(parts[1])
	if !ed25519.Verify(receiptPub, tupleRaw, sigRaw) {
		t.Fatal("buyer_cancel Ed25519 signature failed")
	}
	var tuple map[string]any
	_ = json.Unmarshal(tupleRaw, &tuple)
	if tuple["terminal_state"] != "buyer_cancel" {
		t.Fatalf("terminal_state = %v, want buyer_cancel", tuple["terminal_state"])
	}
	usage := tuple["usage"].(map[string]any)
	if usage["delivered_output_bytes"] != float64(5) || usage["billable_output_tokens"] != float64(3) {
		t.Fatalf("unexpected buyer_cancel usage: %v", usage)
	}
}

func mustMarshalJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
