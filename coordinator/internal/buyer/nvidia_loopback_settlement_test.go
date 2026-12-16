package buyer_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/artifactidentity"
	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/autotune"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/genesis"
	"github.com/augstar/macprovider-coordinator/internal/modelidentity"
	"github.com/augstar/macprovider-coordinator/internal/onboarding"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/tier2"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/rs/zerolog"
)

type stubVerifiedHWProfiles struct {
	profiles map[string]onboarding.VerifiedHardwareProfile
}

func (s *stubVerifiedHWProfiles) LookupVerifiedHardwareProfile(_ context.Context, providerID string) (onboarding.VerifiedHardwareProfile, bool, error) {
	p, ok := s.profiles[providerID]
	return p, ok, nil
}

func buildTestV04Receipt(t *testing.T, priv ed25519.PrivateKey, meta *providerws.SettlementReceiptMetadata, content, finishReason string, promptTok, compTok, termTS int64) string {
	t.Helper()
	delivered := billing.SettlementDeliveredOutputBytes(content)
	var finishPtr *string
	if finishReason != "" {
		finishPtr = &finishReason
	}
	output := billing.SettlementOutput{
		Content:               content,
		Available:             true,
		FinishReason:          finishPtr,
		OutputPrefixStartByte: meta.OutputPrefixStartByte,
		OutputPrefixEndByte:   meta.OutputPrefixStartByte + delivered,
		TerminalState:         billing.TerminalStateNormalDone,
		TerminalStateTSUnixMS: termTS,
	}
	outputHash, _, err := output.Digest()
	if err != nil {
		t.Fatalf("output digest: %v", err)
	}
	tuple := map[string]any{
		"account_scope":                 meta.AccountScope,
		"attempt_n":                     meta.AttemptN,
		"catalog_body_digest":           meta.CatalogBodyDigest,
		"catalog_id":                    meta.CatalogID,
		"expected_catalog_model_hash":   meta.ExpectedCatalogModelHash,
		"issued_at_unix_ms":             termTS,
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
		"terminal_state_ts_unix_ms":     termTS,
		"usage": billing.SettlementUsage{
			BillableInputTokens:  promptTok,
			BillableOutputTokens: compTok,
			DeliveredOutputBytes: delivered,
			ObservedInputTokens:  promptTok,
			ObservedOutputTokens: compTok,
		}.Value(),
	}
	_, canonical, err := billing.CanonicalSHA256Hex(tuple)
	if err != nil {
		t.Fatalf("canonical tuple: %v", err)
	}
	return base64.StdEncoding.EncodeToString(canonical) + "." + base64.StdEncoding.EncodeToString(ed25519.Sign(priv, canonical))
}

type wsNVIDIAFixture struct {
	wsServer     *providerws.Server
	wsHTTP       *httptest.Server
	buyerServer  *buyer.Server
	billingStore *billing.Store
	registry     *pool.Registry
	tokenStore   *auth.Store
	dbPath       string
	db           *sql.DB
	catalog      *autotune.Catalog
	rowIdentity  string
	ggufHash     string
	signerKeyID  string
	artifactSeed string
}

func newWSNVIDIAFixture(t *testing.T, profiles map[string]onboarding.VerifiedHardwareProfile) wsNVIDIAFixture {
	t.Helper()
	tier2.ResetForTest()
	t.Cleanup(tier2.ResetForTest)

	catalogRaw, catalogPubkey := routeSnapshotCatalogFixtureForModel(t, "nvidia-e2e-tier2-catalog", "model-a", time.Now().UTC().Add(time.Hour))
	tier2Cfg := config.Tier2Config{
		ObserveEnabled:                 true,
		CatalogPath:                    writeRouteSnapshotCatalog(t, catalogRaw),
		CatalogPublicKey:               catalogPubkey,
		RequireHashVerified:            true,
		RequireEncryptedLeg:            true,
		AttestationFormats:             []string{"mock"},
		AllowMockAttestation:           true,
		EncryptedLegRekeyAfterRequests: 1000,
		EncryptedLegRekeyAfterSeconds:  3600,
	}
	if err := tier2.Configure(tier2Cfg, zerolog.Nop()); err != nil {
		t.Fatalf("tier2.Configure: %v", err)
	}

	ggufHash := strings.Repeat("c", 64)
	catalogJSON := `{
		"version":"nvidia-e2e-autotune-1",
		"policy_version":"pol-1",
		"generated_at":"` + time.Now().UTC().Add(-time.Hour).Format(time.RFC3339) + `",
		"source":"operator_curated_autotune_candidate_catalog",
		"rows":{"small":{
			"model_id":"model-a",
			"model_revision":"rev-a",
			"model_sha256":"` + buyerTestHash + `",
			"min_ram_gb":16,
			"min_bandwidth_tier":"C",
			"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},
			"runtime_status":"recommendable"
		}}
	}`
	catalog, err := autotune.ParseCatalog([]byte(catalogJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	catalog.SignerKeyID = "k1"
	rowIdentity, ok := catalog.RowIdentity("small")
	if !ok {
		t.Fatal("missing RowIdentity(small)")
	}
	members := []artifactidentity.Member{
		{
			ModelKey:              "small",
			ModelID:               "model-a",
			ArtifactID:            "mlx-4bit",
			HashAlgorithm:         modelidentity.SnapshotManifestV1,
			Hash:                  buyerTestHash,
			IsPrimary:             true,
			RuntimeStatus:         "recommendable",
			MinRAMGB:              16,
			AllowedRuntimeSources: "mlx_cache",
		},
		{
			ModelKey:              "small",
			ModelID:               "model-a",
			ArtifactID:            "gguf-q4",
			HashAlgorithm:         modelidentity.GGUFFileV1,
			Hash:                  ggufHash,
			RuntimeStatus:         "recommendable",
			MinRAMGB:              16,
			AllowedRuntimeSources: "llamacpp_loopback",
		},
	}
	index, err := artifactidentity.New(artifactidentity.Provenance{
		FeedSHA256:             strings.Repeat("e", 64),
		SignerKeyID:            "k1",
		ReleaseID:              catalog.Version,
		CandidateCatalogSHA256: catalog.SHA256,
		FeedGeneratedAt:        time.Now().UTC().Add(-time.Hour),
	}, members)
	if err != nil {
		t.Fatalf("artifactidentity.New: %v", err)
	}

	reqLog, dbPath := openBuyerRequestLog(t)
	t.Cleanup(func() { _ = reqLog.Close() })
	billingStore, err := billing.NewStore(reqLog.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	setSettlementModeForTest(billingStore, billing.RouteSnapshotModeEnforce)
	rewardsCfg := config.Default().Rewards
	snapshotID, err := billingStore.InsertConfigSnapshot(context.Background(), rewardsCfg, time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}

	tokenStore, err := auth.OpenStore(filepath.Join(t.TempDir(), "tokens.db"))
	if err != nil {
		t.Fatalf("auth.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = tokenStore.Close() })

	cfg := config.Default()
	cfg.Auth.RequireProviderTokens = true
	cfg.Providers = nil
	cfg.Tier2 = tier2Cfg
	cfg.ProofOfWeights.RequireAutotuneHelloGate = true

	registry := pool.NewRegistry(nil)
	wsServer := providerws.NewServer(
		cfg,
		registry,
		zerolog.Nop(),
		providerws.WithTokenValidator(tokenStore),
		providerws.WithAutotuneCatalog(catalog),
		providerws.WithAutotuneCatalogEnforcement(true, time.Time{}),
		providerws.WithArtifactIdentitySets(map[string]*artifactidentity.Index{catalog.SHA256: index}),
		providerws.WithVerifiedHardwareProfileChecker(&stubVerifiedHWProfiles{profiles: profiles}),
	)
	wsHTTP := httptest.NewServer(wsServer.Handler())
	t.Cleanup(wsHTTP.Close)

	buyerServer := buyer.NewServer(
		registry,
		zerolog.Nop(),
		time.Now().UTC(),
		buyer.WithGatewayServiceToken("operator-key"),
		buyer.WithRequestLog(reqLog),
		buyer.WithBilling(billingStore, rewardsCfg),
		buyer.WithBillingSnapshotID(snapshotID),
		buyer.WithTier2Config(tier2Cfg),
		buyer.WithRelay(wsServer.DispatchInference, 5*time.Second),
		buyer.WithSettlementRelay(wsServer.DispatchInferenceWithSettlement),
	)

	return wsNVIDIAFixture{
		wsServer:     wsServer,
		wsHTTP:       wsHTTP,
		buyerServer:  buyerServer,
		billingStore: billingStore,
		registry:     registry,
		tokenStore:   tokenStore,
		dbPath:       dbPath,
		db:           reqLog.DB(),
		catalog:      catalog,
		rowIdentity:  rowIdentity,
		ggufHash:     ggufHash,
		signerKeyID:  "k1",
	}
}

func connectNVIDIALoopbackWSClient(t *testing.T, f wsNVIDIAFixture, providerID, hash, alg, runtimeSource string, serveOne bool, content, finishReason string, promptTok, compTok int64) (pool.Provider, <-chan error) {
	t.Helper()
	ctx := context.Background()
	_, token, err := f.tokenStore.IssueToken(ctx, providerID, "host-"+providerID)
	if err != nil {
		t.Fatalf("IssueToken(%s): %v", providerID, err)
	}
	dialer := gobwas.Dialer{
		Header: gobwas.HandshakeHeaderHTTP(http.Header{
			"Authorization": []string{"Bearer " + token},
		}),
	}
	wsEndpoint := "ws" + strings.TrimPrefix(f.wsHTTP.URL, "http") + "/ws/provider"
	conn, _, _, err := dialer.Dial(ctx, wsEndpoint)
	if err != nil {
		t.Fatalf("ws Dial(%s): %v", providerID, err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ecdhPriv, err := ecdh.X25519().GenerateKey(nil)
	if err != nil {
		t.Fatalf("X25519: %v", err)
	}
	receiptPub, receiptPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("Ed25519: %v", err)
	}

	initialPayload, err := json.Marshal(map[string]any{
		"type":                        "auth_request",
		"version":                     2,
		"stage":                       "initial",
		"provider_id":                 providerID,
		"hostname":                    "host-" + providerID,
		"model_id":                    "model-a",
		"model_hash":                  hash,
		"model_hash_algorithm":        alg,
		"runtime_source":              runtimeSource,
		"model_params_b":              8.0,
		"ram_gb":                      24,
		"max_context_tokens":          32768,
		"max_concurrency":             2,
		"throughput_tps_estimate":     85.0,
		"binary_version":              "0.2.0",
		"provider_ecdh_public_key":    base64.RawURLEncoding.EncodeToString(ecdhPriv.PublicKey().Bytes()),
		"provider_receipt_public_key": base64.StdEncoding.EncodeToString(receiptPub),
		"catalog_release_id":          f.catalog.Version,
		"catalog_policy_version":      f.catalog.PolicyVersion,
		"catalog_candidate_sha256":    f.catalog.SHA256,
		"catalog_signer_key_id":       f.signerKeyID,
		"catalog_row_identity":        f.rowIdentity,
		"tier2_capabilities": map[string]any{
			"encrypted_leg":                     true,
			"attestation":                       false,
			"aead_suites":                       []string{tier2.PillarBAEADA256GCM},
			"response_chunk_plaintext_envelope": true,
			"in_band_aead_rekey_v1":             true,
		},
	})
	if err != nil {
		t.Fatalf("marshal initial auth: %v", err)
	}
	if err := wsutil.WriteClientText(conn, initialPayload); err != nil {
		t.Fatalf("write initial auth: %v", err)
	}

	chalRaw, _, err := wsutil.ReadServerData(conn)
	if err != nil {
		t.Fatalf("read auth_challenge: %v", err)
	}
	var chal providerws.AuthChallenge
	if err := json.Unmarshal(chalRaw, &chal); err != nil {
		t.Fatalf("unmarshal auth_challenge: %v", err)
	}

	coordPub, coordPubRaw, err := tier2.ParseX25519PublicKey(chal.CoordinatorECDHPublicKey)
	if err != nil {
		t.Fatalf("DecodeX25519PublicKey: %v", err)
	}
	shared, err := ecdhPriv.ECDH(coordPub)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	keys, err := tier2.DerivePillarBKeysFromSharedSecret(shared, providerID, chal.AssignedID, ecdhPriv.PublicKey().Bytes(), coordPubRaw, chal.SelectedAEADSuite)
	if err != nil {
		t.Fatalf("DerivePillarBKeysFromSharedSecret: %v", err)
	}

	proofPayload, _ := json.Marshal(map[string]any{
		"type":            "auth_request",
		"version":         2,
		"stage":           "proof",
		"auth_attempt_id": chal.AuthAttemptID,
		"provider_id":     providerID,
	})
	if err := wsutil.WriteClientText(conn, proofPayload); err != nil {
		t.Fatalf("write proof: %v", err)
	}

	respRaw, _, err := wsutil.ReadServerData(conn)
	if err != nil {
		t.Fatalf("read auth_response: %v", err)
	}
	var authResp providerws.AuthResponse
	if err := json.Unmarshal(respRaw, &authResp); err != nil || authResp.Status != "accepted" {
		t.Fatalf("auth_response = %+v (err=%v)", authResp, err)
	}

	stateUpdatePayload, _ := json.Marshal(map[string]any{
		"type":  "state_update",
		"state": "ready",
		"metrics_snapshot": map[string]any{
			"slots_free":  2,
			"slots_total": 2,
		},
	})
	if err := wsutil.WriteClientText(conn, stateUpdatePayload); err != nil {
		t.Fatalf("write state_update: %v", err)
	}

	hbPayload, _ := json.Marshal(map[string]any{
		"type":                       "heartbeat",
		"status":                     "ready",
		"model_id":                   "model-a",
		"model_hash":                 hash,
		"model_hash_algorithm":       alg,
		"model_params_b":             8.0,
		"ram_gb":                     24,
		"max_context_tokens":         32768,
		"max_concurrency":            2,
		"slots_free":                 2,
		"slots_total":                2,
		"throughput_tps_estimate":    85.0,
		"requests_served_since_last": 0,
		"avg_latency_ms_since_last":  0.0,
		"throughput_tps_since_last":  0.0,
	})
	if err := wsutil.WriteClientText(conn, hbPayload); err != nil {
		t.Fatalf("write heartbeat: %v", err)
	}

	var admitted pool.Provider
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p, ok := f.registry.Resolve(providerID, authResp.AssignedID)
		if ok && p.State == pool.StateReady && !p.HandshakeAckPending && len(p.PendingReceiptPubkey) == 0 && p.SlotsFree > 0 {
			admitted = p
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if admitted.ProviderID == "" {
		p, ok := f.registry.Resolve(providerID, authResp.AssignedID)
		t.Fatalf("provider %s did not finish activation in registry: ok=%v entry=%+v", providerID, ok, p)
	}

	errCh := make(chan error, 1)
	if serveOne {
		go func() {
			defer close(errCh)
			var c2pSeq, p2cSeq uint64
			for {
				rawReq, _, err := wsutil.ReadServerData(conn)
				if err != nil {
					errCh <- err
					return
				}
				var peek struct {
					Type string `json:"type"`
				}
				if err := json.Unmarshal(rawReq, &peek); err != nil {
					errCh <- err
					return
				}
				if peek.Type != "inference_request" {
					continue
				}
				var encReq struct {
					Type       string                                `json:"type"`
					RequestID  string                                `json:"request_id"`
					Stream     bool                                  `json:"stream"`
					Encrypted  bool                                  `json:"encrypted"`
					Enc        tier2.AEADEnvelopeBody                `json:"enc"`
					Settlement *providerws.SettlementReceiptMetadata `json:"settlement"`
				}
				if err := json.Unmarshal(rawReq, &encReq); err != nil {
					errCh <- err
					return
				}
				if _, err := tier2.OpenPillarBFrame(keys.C2PKey, keys.C2PNonceBase, keys.KeyID, c2pSeq, tier2.AEADFrameAAD{
					Type:       "inference_request",
					Direction:  "c2p",
					RequestID:  encReq.RequestID,
					Stream:     encReq.Stream,
					ProviderID: providerID,
					AssignedID: authResp.AssignedID,
					Seq:        c2pSeq,
				}, tier2.AEADEnvelope{Encrypted: encReq.Encrypted, Enc: encReq.Enc}); err != nil {
					errCh <- fmt.Errorf("open inference_request %s (seq %d): %w", encReq.RequestID, c2pSeq, err)
					return
				}
				c2pSeq++

				var chunkData string
				var receipt string
				var termTS int64
				if encReq.Settlement != nil {
					sseData, _ := json.Marshal(map[string]any{
						"id":     "chatcmpl-nv-e2e",
						"object": "chat.completion.chunk",
						"choices": []map[string]any{{
							"index": 0,
							"delta": map[string]any{"content": content},
							"finish_reason": func() any {
								if finishReason == "" {
									return nil
								}
								return finishReason
							}(),
						}},
						"usage": map[string]any{
							"prompt_tokens":     promptTok,
							"completion_tokens": compTok,
						},
					})
					chunkData = "data: " + string(sseData) + "\n\ndata: [DONE]\n\n"
					termTS = time.Now().UTC().UnixMilli()
					receipt = buildTestV04Receipt(t, receiptPriv, encReq.Settlement, content, finishReason, promptTok, compTok, termTS)
				} else {
					rawProbe, _ := json.Marshal(map[string]any{
						"id": "chatcmpl-probe",
						"choices": []map[string]any{{
							"index":   0,
							"message": map[string]any{"role": "assistant", "content": "ok"},
						}},
					})
					chunkData = string(rawProbe)
				}

				plainEnvelope, _ := json.Marshal(map[string]any{
					"type": "inference_response_chunk_plaintext",
					"seq":  0,
					"data": chunkData,
				})
				chunkEnv, err := tier2.SealPillarBFrame(keys.P2CKey, keys.P2CNonceBase, keys.KeyID, p2cSeq, tier2.AEADFrameAAD{
					Type:       "inference_response_chunk",
					Direction:  "p2c",
					RequestID:  encReq.RequestID,
					Stream:     encReq.Stream,
					ProviderID: providerID,
					AssignedID: authResp.AssignedID,
					Seq:        p2cSeq,
				}, plainEnvelope)
				if err != nil {
					errCh <- err
					return
				}
				p2cSeq++
				chunkFrame, _ := json.Marshal(map[string]any{
					"type":       "inference_response_chunk",
					"request_id": encReq.RequestID,
					"encrypted":  true,
					"enc":        chunkEnv.Enc,
				})
				if err := wsutil.WriteClientText(conn, chunkFrame); err != nil {
					errCh <- err
					return
				}

				usageJSON, _ := json.Marshal(map[string]any{
					"prompt_tokens":     promptTok,
					"completion_tokens": compTok,
				})
				endPlain, _ := json.Marshal(providerws.InferenceResponseEnd{
					Type:                  "inference_response_end",
					RequestID:             encReq.RequestID,
					Status:                "complete",
					ChunksSent:            1,
					Usage:                 usageJSON,
					Receipt:               receipt,
					TerminalStateTSUnixMS: termTS,
				})
				endEnv, err := tier2.SealPillarBFrame(keys.P2CKey, keys.P2CNonceBase, keys.KeyID, p2cSeq, tier2.AEADFrameAAD{
					Type:       "inference_response_end",
					Direction:  "p2c",
					RequestID:  encReq.RequestID,
					Stream:     encReq.Stream,
					ProviderID: providerID,
					AssignedID: authResp.AssignedID,
					Seq:        p2cSeq,
				}, endPlain)
				if err != nil {
					errCh <- err
					return
				}
				p2cSeq++
				endFrame, _ := json.Marshal(map[string]any{
					"type":       "inference_response_end",
					"request_id": encReq.RequestID,
					"encrypted":  true,
					"enc":        endEnv.Enc,
				})
				if err := wsutil.WriteClientText(conn, endFrame); err != nil {
					errCh <- err
					return
				}
				if encReq.Settlement != nil {
					return
				}
			}
		}()
	} else {
		close(errCh)
	}
	return admitted, errCh
}

func TestVerifiedNVIDIALoopback_EndToEndWSPaidSettlement(t *testing.T) {
	t.Run("verified_nvidia_paid_route_and_credit", func(t *testing.T) {
		profiles := map[string]onboarding.VerifiedHardwareProfile{
			"nv-verified": {
				ProviderID:      "nv-verified",
				ChipNormalized:  "nvidia rtx 4090",
				UnifiedMemoryGB: 24,
				Verified:        true,
			},
		}
		f := newWSNVIDIAFixture(t, profiles)
		admitted, errCh := connectNVIDIALoopbackWSClient(t, f, "nv-verified", f.ggufHash, modelidentity.GGUFFileV1, "llamacpp_loopback", true, "hello nvidia", "stop", 12, 5)
		if admitted.AdmissionSandboxed || !admitted.VerifiedNVIDIALoopback || !admitted.RoutingEligible() {
			t.Fatalf("expected non-sandboxed routable verified NVIDIA entry, got sandboxed=%v verifiedNV=%v routable=%v", admitted.AdmissionSandboxed, admitted.VerifiedNVIDIALoopback, admitted.RoutingEligible())
		}

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer operator-key")
		req.Header.Set("X-MacProvider-Account", "acct_buyer_nvidia")
		rr := httptest.NewRecorder()
		f.buyerServer.Handler().ServeHTTP(rr, req)
		if err := <-errCh; err != nil {
			t.Fatalf("ws provider loop error: %v", err)
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("chat completions status=%d body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "hello nvidia") {
			t.Fatalf("expected streamed output to contain 'hello nvidia', got %s", rr.Body.String())
		}

		var poolID sql.NullString
		var rawSnapJSON, spec008Status string
		if err := f.db.QueryRow(`
			SELECT pool_id, route_snapshot_json, spec008_hash_status
			FROM settlement_route_snapshots`).
			Scan(&poolID, &rawSnapJSON, &spec008Status); err != nil {
			t.Fatalf("query settlement_route_snapshots: %v", err)
		}
		if poolID.Valid {
			t.Fatalf("expected global empty pool_id, got %v", poolID)
		}
		var recordedSnap billing.RouteSnapshot
		if err := json.Unmarshal([]byte(rawSnapJSON), &recordedSnap); err != nil {
			t.Fatalf("unmarshal route_snapshot_json: %v", err)
		}
		if recordedSnap.RuntimeSource != "" ||
			recordedSnap.ArtifactID != "gguf-q4" ||
			recordedSnap.ArtifactHash != f.ggufHash ||
			recordedSnap.ArtifactHashAlgorithm != modelidentity.GGUFFileV1 ||
			recordedSnap.ArtifactFeedSHA256 == "" ||
			recordedSnap.ArtifactFeedSignerKeyID != "k1" ||
			recordedSnap.ArtifactCandidateCatalogSHA256 == "" ||
			spec008Status != "hash_verified" {
			t.Fatalf("unexpected route snapshot payload: %+v status=%q", recordedSnap, spec008Status)
		}

		var gross, providerCredits, quarantined, payableCount int64
		if err := f.db.QueryRow(`SELECT gross_credits, provider_credits, quarantined FROM ledger_request_credits WHERE provider_id = 'nv-verified'`).
			Scan(&gross, &providerCredits, &quarantined); err != nil {
			t.Fatalf("query ledger_request_credits: %v", err)
		}
		if gross <= 0 || providerCredits <= 0 || quarantined != 0 {
			t.Fatalf("expected positive unquarantined credits, got gross=%d provider=%d quarantined=%d", gross, providerCredits, quarantined)
		}
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM spec022_payable_request_credits WHERE provider_id = 'nv-verified' AND provider_credits > 0`).
			Scan(&payableCount); err != nil || payableCount != 1 {
			t.Fatalf("spec022_payable_request_credits count=%d err=%v, want 1", payableCount, err)
		}

		var usageSource, terminalState string
		if err := f.db.QueryRow(`SELECT usage_source, terminal_state FROM settlement_attempt_outputs WHERE provider_id = 'nv-verified'`).
			Scan(&usageSource, &terminalState); err != nil {
			t.Fatalf("query settlement_attempt_outputs: %v", err)
		}
		if usageSource != billing.UsageSourceCoordinatorObserved || terminalState != billing.TerminalStateNormalDone {
			t.Fatalf("attempt output = (%q, %q), want (%q, %q)", usageSource, terminalState, billing.UsageSourceCoordinatorObserved, billing.TerminalStateNormalDone)
		}

		var outcome, result string
		var closed bool
		if err := f.db.QueryRow(`SELECT settlement_outcome, receipt_result, closed FROM settlement_receipt_verdicts WHERE provider_id = 'nv-verified'`).
			Scan(&outcome, &result, &closed); err != nil {
			t.Fatalf("query settlement_receipt_verdicts: %v", err)
		}
		if !closed || outcome != billing.SettlementOutcomeVerified || result != "valid" {
			t.Fatalf("verdict = (closed=%v outcome=%q result=%q), want (true, %q, valid)", closed, outcome, result, billing.SettlementOutcomeVerified)
		}

		hw := genesis.NormalizeHardware(genesis.VerifiedHardwareInput{
			AdmittedChipNormalized: admitted.AdmittedChipNormalized,
			AdmittedMemoryGB:       admitted.AdmittedUnifiedMemoryGB,
			RuntimeSource:          admitted.RuntimeSource,
			PGChipNormalized:       profiles["nv-verified"].ChipNormalized,
			PGMemoryGB:             profiles["nv-verified"].UnifiedMemoryGB,
			PGVerified:             profiles["nv-verified"].Verified,
		})
		if !hw.Eligible || hw.Class != genesis.HardwareClassNVIDIA {
			t.Fatalf("genesis NormalizeHardware = %+v, want Eligible NVIDIA", hw)
		}
	})

	t.Run("unverified_nvidia_and_apple_stay_sandboxed_and_zero_billed", func(t *testing.T) {
		profiles := map[string]onboarding.VerifiedHardwareProfile{
			"nv-unverified": {
				ProviderID:      "nv-unverified",
				ChipNormalized:  "nvidia rtx 4090",
				UnifiedMemoryGB: 24,
				Verified:        false,
			},
			"apple-verified": {
				ProviderID:      "apple-verified",
				ChipNormalized:  "apple m4 max",
				UnifiedMemoryGB: 64,
				Verified:        true,
			},
		}
		f := newWSNVIDIAFixture(t, profiles)
		for _, pid := range []string{"nv-unverified", "apple-verified"} {
			entry, _ := connectNVIDIALoopbackWSClient(t, f, pid, f.ggufHash, modelidentity.GGUFFileV1, "llamacpp_loopback", false, "", "", 0, 0)
			if !entry.AdmissionSandboxed || entry.VerifiedNVIDIALoopback || entry.RoutingEligible() {
				t.Fatalf("%s must stay sandboxed & non-routable, got sandboxed=%v verifiedNV=%v routable=%v", pid, entry.AdmissionSandboxed, entry.VerifiedNVIDIALoopback, entry.RoutingEligible())
			}
		}

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer operator-key")
		req.Header.Set("X-MacProvider-Account", "acct_buyer_nvidia")
		rr := httptest.NewRecorder()
		f.buyerServer.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 when only sandboxed loopback nodes present, got %d body=%s", rr.Code, rr.Body.String())
		}

		var snapCount, creditCount int64
		_ = f.db.QueryRow(`SELECT COUNT(*) FROM settlement_route_snapshots`).Scan(&snapCount)
		_ = f.db.QueryRow(`SELECT COUNT(*) FROM ledger_request_credits`).Scan(&creditCount)
		if snapCount != 0 || creditCount != 0 {
			t.Fatalf("expected 0 route snapshots & 0 ledger credits for sandboxed sessions, got snapshots=%d credits=%d", snapCount, creditCount)
		}
	})

	t.Run("observe_mode_blocks_verified_nvidia_paid_routing_and_settlement", func(t *testing.T) {
		profiles := map[string]onboarding.VerifiedHardwareProfile{
			"nv-obs": {
				ProviderID:      "nv-obs",
				ChipNormalized:  "nvidia rtx 4090",
				UnifiedMemoryGB: 24,
				Verified:        true,
			},
		}
		f := newWSNVIDIAFixture(t, profiles)
		setSettlementModeForTest(f.billingStore, billing.RouteSnapshotModeObserve)
		admitted, _ := connectNVIDIALoopbackWSClient(t, f, "nv-obs", f.ggufHash, modelidentity.GGUFFileV1, "llamacpp_loopback", false, "", "", 0, 0)
		if admitted.AdmissionSandboxed || !admitted.VerifiedNVIDIALoopback {
			t.Fatalf("unexpected admission flags: %+v", admitted)
		}

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer operator-key")
		req.Header.Set("X-MacProvider-Account", "acct_buyer_obs")
		rr := httptest.NewRecorder()
		f.buyerServer.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 for verified NVIDIA in observe mode, got %d body=%s", rr.Code, rr.Body.String())
		}

		var snapCount, creditCount int64
		_ = f.db.QueryRow(`SELECT COUNT(*) FROM settlement_route_snapshots`).Scan(&snapCount)
		_ = f.db.QueryRow(`SELECT COUNT(*) FROM ledger_request_credits`).Scan(&creditCount)
		if snapCount != 0 || creditCount != 0 {
			t.Fatalf("observe mode leaked snapshots=%d or credits=%d", snapCount, creditCount)
		}
	})

	t.Run("separate_route_snapshot_journal_mirrors_before_hotpath", func(t *testing.T) {
		profiles := map[string]onboarding.VerifiedHardwareProfile{
			"nv-journal": {
				ProviderID:      "nv-journal",
				ChipNormalized:  "nvidia rtx 4090",
				UnifiedMemoryGB: 24,
				Verified:        true,
			},
		}
		f := newWSNVIDIAFixture(t, profiles)
		journalDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "route_journal.db"))
		if err != nil {
			t.Fatalf("open journal DB: %v", err)
		}
		t.Cleanup(func() { _ = journalDB.Close() })
		f.billingStore.SetRouteSnapshotJournalDB(journalDB)
		if err := f.billingStore.InitRouteSnapshotJournal(context.Background()); err != nil {
			t.Fatalf("InitRouteSnapshotJournal: %v", err)
		}

		_, errCh := connectNVIDIALoopbackWSClient(t, f, "nv-journal", f.ggufHash, modelidentity.GGUFFileV1, "llamacpp_loopback", true, "journal mirror ok", "stop", 14, 6)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer operator-key")
		req.Header.Set("X-MacProvider-Account", "acct_buyer_journal")
		rr := httptest.NewRecorder()
		f.buyerServer.Handler().ServeHTTP(rr, req)
		if err := <-errCh; err != nil {
			t.Fatalf("ws provider loop error: %v", err)
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("chat status=%d body=%s", rr.Code, rr.Body.String())
		}

		var providerCredits, quarantined int64
		if err := f.db.QueryRow(`SELECT provider_credits, quarantined FROM ledger_request_credits WHERE provider_id = 'nv-journal'`).
			Scan(&providerCredits, &quarantined); err != nil {
			t.Fatalf("query ledger_request_credits: %v", err)
		}
		if providerCredits <= 0 || quarantined != 0 {
			t.Fatalf("separate route snapshot journal caused quarantine or zero credit: provider=%d quarantined=%d", providerCredits, quarantined)
		}
		var mirroredCount int64
		if err := journalDB.QueryRow(`SELECT COUNT(*) FROM settlement_route_snapshot_journal WHERE provider_id = 'nv-journal' AND mirrored_at_utc IS NOT NULL`).
			Scan(&mirroredCount); err != nil || mirroredCount != 1 {
			t.Fatalf("expected 1 mirrored journal row, got %d (err=%v)", mirroredCount, err)
		}
	})
}
