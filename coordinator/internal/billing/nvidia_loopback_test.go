package billing

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/jcs"
	"github.com/augstar/macprovider-coordinator/internal/modelidentity"
)

func insertVerifiedNVIDIALoopbackRouteSnapshot(t *testing.T, store *Store, id SettlementReceiptIdentity, pubkey ed25519.PublicKey, modelHash string) (RouteSnapshot, string) {
	t.Helper()
	keyID, err := ReceiptKeyID(pubkey)
	if err != nil {
		t.Fatalf("ReceiptKeyID: %v", err)
	}
	nowMS := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	sessionID := "sess-nv-1"
	generationID := "gen-nv-1"
	snap := RouteSnapshot{
		AccountScope:                       id.AccountScope,
		RequestID:                          id.RequestID,
		AttemptN:                           id.AttemptN,
		ProviderID:                         id.ProviderID,
		ProviderSessionID:                  &sessionID,
		ProviderGenerationID:               &generationID,
		PaidEntrypoint:                     PaidEntrypointCoordinatorBuyerChat,
		ProviderReceiptKeyID:               keyID,
		ProviderReceiptKeySource:           "auth_session",
		ModelID:                            "model-a",
		ProviderReportedModelHash:          modelHash,
		ProviderReportedModelHashAlgorithm: modelidentity.GGUFFileV1,
		ExpectedCatalogModelHash:           modelHash,
		ExpectedCatalogModelHashAlgorithm:  modelidentity.GGUFFileV1,
		CatalogID:                          "test-cat",
		CatalogBodyDigest:                  strings.Repeat("b", 64),
		CatalogSignatureKeyID:              "k1",
		CatalogSignaturePubkeyFingerprint:  "ed25519-sha256:" + strings.Repeat("5", 64),
		CatalogExpiresAtUnixMS:             nowMS + 3600*1000,
		Spec008HashStatus:                  "hash_verified",
		RouteSnapshotPolicyVersion:         RouteSnapshotPolicyVersion,
		RouteSnapshotMode:                  RouteSnapshotModeEnforce,
		PromptHash:                         strings.Repeat("d", 64),
		PromptHashBasis:                    PromptHashBasisCoordinatorV1,
		RouteDecisionTSUnixMS:              nowMS,
		RequestStartTSUnixMS:               nowMS,
		PendingDeadlineSeconds:             300,
		ArtifactFeedSHA256:                 strings.Repeat("e", 64),
		ArtifactID:                         "gguf-q4",
		ArtifactHash:                       modelHash,
		ArtifactHashAlgorithm:              modelidentity.GGUFFileV1,
		ArtifactFeedSignerKeyID:            "feed-signer-1",
		ArtifactCandidateCatalogSHA256:     strings.Repeat("f", 64),
	}
	digest, err := store.InsertRouteSnapshot(context.Background(), snap)
	if err != nil {
		t.Fatalf("InsertRouteSnapshot: %v", err)
	}
	return snap, digest
}

func TestWriteHotPathAndRecovery_VerifiedNVIDIALoopbackSettles(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	modelHash := strings.Repeat("c", 64)
	input, row := testHotPathInput(t, store)
	input.ProviderRuntimeSource = "llamacpp_loopback"
	scope := AccountScopeForSettlement("")
	id := SettlementReceiptIdentity{
		AccountScope: scope,
		RequestID:    input.RequestID,
		AttemptN:     int64(input.AttemptN),
		ProviderID:   input.ProviderID,
	}
	snap, routeDigest := insertVerifiedNVIDIALoopbackRouteSnapshot(t, store, id, pub, modelHash)

	content := "hello verified gpu"
	output := SettlementOutput{
		Content:               content,
		OutputPrefixStartByte: 0,
		OutputPrefixEndByte:   int64(len(content)),
		TerminalState:         TerminalStateNormalDone,
	}
	outputHash, _, err := jcs.CanonicalSHA256Hex(output.Value())
	if err != nil {
		t.Fatalf("CanonicalSHA256Hex(output): %v", err)
	}
	termTS := snap.RequestStartTSUnixMS + 50
	promptN := *input.PromptTokens
	compN := *input.CompletionTokens
	header := signTestV04ReceiptHeader(t, priv, map[string]any{
		"account_scope":                 scope,
		"attempt_n":                     snap.AttemptN,
		"catalog_body_digest":           snap.CatalogBodyDigest,
		"catalog_id":                    snap.CatalogID,
		"expected_catalog_model_hash":   modelHash,
		"issued_at_unix_ms":             termTS,
		"model_hash":                    modelHash,
		"model_id":                      snap.ModelID,
		"output_hash":                   outputHash,
		"output_prefix_end_byte":        output.OutputPrefixEndByte,
		"output_prefix_start_byte":      output.OutputPrefixStartByte,
		"prompt_hash":                   snap.PromptHash,
		"provider_id":                   snap.ProviderID,
		"provider_receipt_key_id":       snap.ProviderReceiptKeyID,
		"receipt_version":               "4",
		"request_id":                    snap.RequestID,
		"route_snapshot_digest":         routeDigest,
		"route_snapshot_mode":           snap.RouteSnapshotMode,
		"route_snapshot_policy_version": snap.RouteSnapshotPolicyVersion,
		"signature_key_alg":             "Ed25519",
		"terminal_state":                TerminalStateNormalDone,
		"terminal_state_ts_unix_ms":     termTS,
		"usage": SettlementUsage{
			BillableInputTokens:  promptN,
			BillableOutputTokens: compN,
			DeliveredOutputBytes: int64(len(content)),
			ObservedInputTokens:  promptN,
			ObservedOutputTokens: compN,
		}.Value(),
	})

	input.SettlementPolicyMode = RouteSnapshotModeEnforce
	input.VerifiedNVIDIALoopback = true
	input.VerifiedNVIDIALoopbackAccountScope = scope
	input.VerifiedNVIDIALoopbackRouteDigest = routeDigest
	input.VerifiedNVIDIALoopbackReceipt = header
	input.VerifiedNVIDIALoopbackReceiptPubkey = pub
	input.SettlementAttemptOutput = &SettlementAttemptOutput{
		AccountScope:          scope,
		RequestID:             input.RequestID,
		AttemptN:              id.AttemptN,
		ProviderID:            input.ProviderID,
		Output:                output,
		OutputAvailable:       true,
		UsageSource:           UsageSourceCoordinatorObserved,
		TerminalStateTSUnixMS: termTS,
		Usage: SettlementUsage{
			BillableInputTokens:  promptN,
			BillableOutputTokens: compN,
			DeliveredOutputBytes: int64(len(content)),
			ObservedInputTokens:  promptN,
			ObservedOutputTokens: compN,
		},
	}

	if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
		t.Fatalf("WriteHotPath: %v", err)
	}
	if _, err := store.MaterializePendingSettlementAttemptOutputs(ctx, 10); err != nil {
		t.Fatalf("MaterializePendingSettlementAttemptOutputs: %v", err)
	}
	var gross, provider, quarantined int64
	if err := store.db.QueryRow(`SELECT gross_credits, provider_credits, quarantined FROM ledger_request_credits WHERE request_id = ?`, row.RequestID).
		Scan(&gross, &provider, &quarantined); err != nil {
		t.Fatalf("query ledger credit: %v", err)
	}
	if gross <= 0 || provider <= 0 || quarantined != 0 {
		t.Fatalf("expected positive unquarantined credit, got gross=%d provider=%d quarantined=%d", gross, provider, quarantined)
	}

	state, err := store.IngestSettlementReceipt(ctx, SettlementReceiptIngestionInput{
		SettlementReceiptIdentity: id,
		Header:                    header,
		ProviderReceiptPubkey:     pub,
		receiptReceivedUnixMS:     termTS + 10,
	})
	if err != nil {
		t.Fatalf("IngestSettlementReceipt: %v", err)
	}
	if !state.Closed || state.SettlementOutcome != SettlementOutcomeVerified {
		t.Fatalf("expected verified closed settlement, got closed=%v outcome=%q reason=%q", state.Closed, state.SettlementOutcome, state.Reason)
	}

	// Verify RecoverLedger rebuilds unquarantined credits when hot-path failed after request_log
	// (only if verified NVIDIA loopback has matching global GGUF route snapshot + coordinator_observed output),
	// and quarantines unreceipted/non-coordinator_observed fallbacks as LoopbackRuntimeNotSettlementEligible.
	for _, recCase := range []struct {
		name           string
		reqID          string
		withOutput     bool
		usageSource    string
		wantQuarantine int64
		wantReason     string
	}{
		{
			name:           "verified_nvidia_recovers_positive_credit",
			reqID:          "req-nv-rec-ok",
			withOutput:     true,
			usageSource:    UsageSourceCoordinatorObserved,
			wantQuarantine: 0,
		},
		{
			name:           "missing_coordinator_observed_output_quarantined",
			reqID:          "req-nv-rec-no-out",
			withOutput:     false,
			wantQuarantine: 1,
			wantReason:     LoopbackRuntimeNotSettlementEligible,
		},
		{
			name:           "pool_attested_output_without_pool_quarantined",
			reqID:          "req-nv-rec-pool-att",
			withOutput:     true,
			usageSource:    UsageSourcePoolOperatorAttested,
			wantQuarantine: 1,
			wantReason:     LoopbackRuntimeNotSettlementEligible,
		},
	} {
		t.Run(recCase.name, func(t *testing.T) {
			recReqStore, recStore := newRequestAndBillingStores(t)
			recIn, recRow := testHotPathInput(t, recStore)
			recRow.RequestID = recCase.reqID
			recIn.RequestID = recCase.reqID
			recIn.ProviderRuntimeSource = "llamacpp_loopback"
			if err := recStore.WriteRequestLogWithIdentity(ctx, recReqStore, recRow, recIn); err != nil {
				t.Fatalf("WriteRequestLogWithIdentity: %v", err)
			}
			recID := SettlementReceiptIdentity{
				AccountScope: scope,
				RequestID:    recCase.reqID,
				AttemptN:     int64(recIn.AttemptN),
				ProviderID:   recIn.ProviderID,
			}
			insertVerifiedNVIDIALoopbackRouteSnapshot(t, recStore, recID, pub, modelHash)
			if recCase.withOutput {
				if _, err := recStore.InsertSettlementAttemptOutput(ctx, SettlementAttemptOutput{
					AccountScope:          scope,
					RequestID:             recCase.reqID,
					AttemptN:              recID.AttemptN,
					ProviderID:            recIn.ProviderID,
					Output:                output,
					OutputAvailable:       true,
					UsageSource:           recCase.usageSource,
					TerminalStateTSUnixMS: termTS,
					Usage: SettlementUsage{
						BillableInputTokens:  promptN,
						BillableOutputTokens: compN,
						DeliveredOutputBytes: int64(len(content)),
						ObservedInputTokens:  promptN,
						ObservedOutputTokens: compN,
					},
				}); err != nil {
					t.Fatalf("InsertSettlementAttemptOutput: %v", err)
				}
			}
			if err := recStore.RecoverLedger(ctx, RecoverInput{
				ScanFrom: recRow.TSUtc.Add(-time.Minute),
				ScanTo:   recRow.TSUtc.Add(time.Minute),
				Source:   "startup_scan",
			}); err != nil {
				t.Fatalf("RecoverLedger: %v", err)
			}
			var recProvider, recQuarantined int64
			var recReason *string
			if err := recStore.db.QueryRow(`SELECT provider_credits, quarantined, quarantine_reason FROM ledger_request_credits WHERE request_id = ?`, recCase.reqID).
				Scan(&recProvider, &recQuarantined, &recReason); err != nil {
				t.Fatalf("query recovered ledger credit: %v", err)
			}
			if recQuarantined != recCase.wantQuarantine {
				t.Fatalf("%s: quarantined=%d (reason=%v), want %d", recCase.name, recQuarantined, recReason, recCase.wantQuarantine)
			}
			if recCase.wantQuarantine == 0 && recProvider != provider {
				t.Fatalf("%s: recovered provider_credits=%d, want %d", recCase.name, recProvider, provider)
			}
			if recCase.wantQuarantine == 1 && (recProvider != 0 || recReason == nil || *recReason != recCase.wantReason) {
				t.Fatalf("%s: expected 0 provider credit & reason %q, got provider=%d reason=%v", recCase.name, recCase.wantReason, recProvider, recReason)
			}
		})
	}
}

func TestWriteHotPath_VerifiedNVIDIALoopbackRejectsForgedOrUnreceipted(t *testing.T) {
	ctx := context.Background()
	for name, mutate := range map[string]func(*HotPathInput){
		"flag_true_without_receipt": func(in *HotPathInput) {
			in.SettlementPolicyMode = RouteSnapshotModeEnforce
			in.VerifiedNVIDIALoopback = true
		},
		"wrong_runtime_source_ollama": func(in *HotPathInput) {
			in.SettlementPolicyMode = RouteSnapshotModeEnforce
			in.ProviderRuntimeSource = "ollama_loopback"
			in.VerifiedNVIDIALoopback = true
		},
		"observe_policy_mode_rejected": func(in *HotPathInput) {
			in.SettlementPolicyMode = RouteSnapshotModeObserve
			in.VerifiedNVIDIALoopback = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			input, row := testHotPathInput(t, store)
			input.ProviderRuntimeSource = "llamacpp_loopback"
			mutate(&input)
			// Even if the caller passes a coordinator_observed SettlementAttemptOutput
			// with non-zero billable tokens, rejected hot-path writes MUST sanitize
			// it to byte_estimated with 0/0 billable tokens so recovery cannot pay it.
			promptN := *input.PromptTokens
			compN := *input.CompletionTokens
			input.SettlementAttemptOutput = &SettlementAttemptOutput{
				AccountScope:    AccountScopeForSettlement(""),
				RequestID:       input.RequestID,
				AttemptN:        int64(input.AttemptN),
				ProviderID:      input.ProviderID,
				UsageSource:     UsageSourceCoordinatorObserved,
				OutputAvailable: true,
				Output: SettlementOutput{
					Content:               "tampered",
					OutputPrefixStartByte: 0,
					OutputPrefixEndByte:   8,
					TerminalState:         TerminalStateNormalDone,
				},
				TerminalStateTSUnixMS: row.TSUtc.UnixMilli(),
				Usage: SettlementUsage{
					BillableInputTokens:  promptN,
					BillableOutputTokens: compN,
					DeliveredOutputBytes: 8,
					ObservedInputTokens:  promptN,
					ObservedOutputTokens: compN,
				},
			}
			if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
				t.Fatalf("WriteHotPath: %v", err)
			}
			if _, err := store.MaterializePendingSettlementAttemptOutputs(ctx, 10); err != nil {
				t.Fatalf("MaterializePendingSettlementAttemptOutputs: %v", err)
			}
			var gross, provider, quarantined int64
			var reason *string
			if err := store.db.QueryRow(`SELECT gross_credits, provider_credits, quarantined, quarantine_reason FROM ledger_request_credits WHERE request_id = ?`, row.RequestID).
				Scan(&gross, &provider, &quarantined, &reason); err != nil {
				t.Fatalf("query ledger credit: %v", err)
			}
			if gross != 0 || provider != 0 || quarantined != 1 || reason == nil || *reason != LoopbackRuntimeNotSettlementEligible {
				t.Fatalf("expected zero quarantined credit (%s), got gross=%d provider=%d quarantined=%d reason=%v", LoopbackRuntimeNotSettlementEligible, gross, provider, quarantined, reason)
			}
			var usageSource, usageCanonical string
			if err := store.db.QueryRow(`SELECT usage_source, usage_canonical_json FROM settlement_attempt_outputs WHERE request_id = ?`, row.RequestID).
				Scan(&usageSource, &usageCanonical); err != nil {
				t.Fatalf("query settlement_attempt_outputs: %v", err)
			}
			if usageSource != UsageSourceByteEstimated {
				t.Fatalf("rejected loopback usage_source=%q, want %q", usageSource, UsageSourceByteEstimated)
			}
			var usageMap map[string]int64
			if err := json.Unmarshal([]byte(usageCanonical), &usageMap); err != nil {
				t.Fatalf("unmarshal usage_canonical_json: %v", err)
			}
			if usageMap["billable_input_tokens"] != 0 || usageMap["billable_output_tokens"] != 0 {
				t.Fatalf("rejected loopback billable tokens must be zeroed, got %+v", usageMap)
			}
		})
	}
}

func TestWriteHotPathAndRecovery_ObserveModeRouteSnapshotRejected(t *testing.T) {
	ctx := context.Background()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	modelHash := strings.Repeat("c", 64)
	scope := AccountScopeForSettlement("")

	// 1. Hot-path with valid Ed25519 receipt over an observe-mode route snapshot must quarantine.
	t.Run("hotpath_observe_snapshot_rejected", func(t *testing.T) {
		reqStore, store := newRequestAndBillingStores(t)
		input, row := testHotPathInput(t, store)
		input.ProviderRuntimeSource = "llamacpp_loopback"
		input.SettlementPolicyMode = RouteSnapshotModeEnforce
		id := SettlementReceiptIdentity{
			AccountScope: scope,
			RequestID:    input.RequestID,
			AttemptN:     int64(input.AttemptN),
			ProviderID:   input.ProviderID,
		}
		keyID, _ := ReceiptKeyID(pub)
		nowMS := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
		sessionID := "sess-nv-obs"
		genID := "gen-nv-obs"
		obsSnap := RouteSnapshot{
			AccountScope:                       id.AccountScope,
			RequestID:                          id.RequestID,
			AttemptN:                           id.AttemptN,
			ProviderID:                         id.ProviderID,
			ProviderSessionID:                  &sessionID,
			ProviderGenerationID:               &genID,
			PaidEntrypoint:                     PaidEntrypointCoordinatorBuyerChat,
			ProviderReceiptKeyID:               keyID,
			ProviderReceiptKeySource:           "auth_session",
			ModelID:                            "model-a",
			ProviderReportedModelHash:          modelHash,
			ProviderReportedModelHashAlgorithm: modelidentity.GGUFFileV1,
			ExpectedCatalogModelHash:           modelHash,
			ExpectedCatalogModelHashAlgorithm:  modelidentity.GGUFFileV1,
			CatalogID:                          "test-cat",
			CatalogBodyDigest:                  strings.Repeat("b", 64),
			CatalogSignatureKeyID:              "k1",
			CatalogSignaturePubkeyFingerprint:  "ed25519-sha256:" + strings.Repeat("5", 64),
			CatalogExpiresAtUnixMS:             nowMS + 3600*1000,
			Spec008HashStatus:                  "hash_verified",
			RouteSnapshotPolicyVersion:         RouteSnapshotPolicyVersion,
			RouteSnapshotMode:                  RouteSnapshotModeObserve,
			PromptHash:                         strings.Repeat("d", 64),
			PromptHashBasis:                    PromptHashBasisCoordinatorV1,
			RouteDecisionTSUnixMS:              nowMS,
			RequestStartTSUnixMS:               nowMS,
			PendingDeadlineSeconds:             300,
			ArtifactFeedSHA256:                 strings.Repeat("e", 64),
			ArtifactID:                         "gguf-q4",
			ArtifactHash:                       modelHash,
			ArtifactHashAlgorithm:              modelidentity.GGUFFileV1,
			ArtifactFeedSignerKeyID:            "feed-signer-1",
			ArtifactCandidateCatalogSHA256:     strings.Repeat("f", 64),
		}
		routeDigest, err := store.InsertRouteSnapshot(ctx, obsSnap)
		if err != nil {
			t.Fatalf("InsertRouteSnapshot: %v", err)
		}
		content := "hello obs"
		output := SettlementOutput{
			Content:               content,
			OutputPrefixStartByte: 0,
			OutputPrefixEndByte:   int64(len(content)),
			TerminalState:         TerminalStateNormalDone,
		}
		outputHash, _, _ := jcs.CanonicalSHA256Hex(output.Value())
		termTS := nowMS + 50
		promptN := *input.PromptTokens
		compN := *input.CompletionTokens
		header := signTestV04ReceiptHeader(t, priv, map[string]any{
			"account_scope":                 scope,
			"attempt_n":                     obsSnap.AttemptN,
			"catalog_body_digest":           obsSnap.CatalogBodyDigest,
			"catalog_id":                    obsSnap.CatalogID,
			"expected_catalog_model_hash":   modelHash,
			"issued_at_unix_ms":             termTS,
			"model_hash":                    modelHash,
			"model_id":                      obsSnap.ModelID,
			"output_hash":                   outputHash,
			"output_prefix_end_byte":        output.OutputPrefixEndByte,
			"output_prefix_start_byte":      output.OutputPrefixStartByte,
			"prompt_hash":                   obsSnap.PromptHash,
			"provider_id":                   obsSnap.ProviderID,
			"provider_receipt_key_id":       obsSnap.ProviderReceiptKeyID,
			"receipt_version":               "4",
			"request_id":                    obsSnap.RequestID,
			"route_snapshot_digest":         routeDigest,
			"route_snapshot_mode":           RouteSnapshotModeObserve,
			"route_snapshot_policy_version": obsSnap.RouteSnapshotPolicyVersion,
			"signature_key_alg":             "Ed25519",
			"terminal_state":                TerminalStateNormalDone,
			"terminal_state_ts_unix_ms":     termTS,
			"usage": SettlementUsage{
				BillableInputTokens:  promptN,
				BillableOutputTokens: compN,
				DeliveredOutputBytes: int64(len(content)),
				ObservedInputTokens:  promptN,
				ObservedOutputTokens: compN,
			}.Value(),
		})
		input.VerifiedNVIDIALoopback = true
		input.VerifiedNVIDIALoopbackAccountScope = scope
		input.VerifiedNVIDIALoopbackRouteDigest = routeDigest
		input.VerifiedNVIDIALoopbackReceipt = header
		input.VerifiedNVIDIALoopbackReceiptPubkey = pub
		input.SettlementAttemptOutput = &SettlementAttemptOutput{
			AccountScope:          scope,
			RequestID:             input.RequestID,
			AttemptN:              id.AttemptN,
			ProviderID:            input.ProviderID,
			Output:                output,
			OutputAvailable:       true,
			UsageSource:           UsageSourceCoordinatorObserved,
			TerminalStateTSUnixMS: termTS,
			Usage: SettlementUsage{
				BillableInputTokens:  promptN,
				BillableOutputTokens: compN,
				DeliveredOutputBytes: int64(len(content)),
				ObservedInputTokens:  promptN,
				ObservedOutputTokens: compN,
			},
		}
		if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
			t.Fatalf("WriteHotPath: %v", err)
		}
		if _, err := store.MaterializePendingSettlementAttemptOutputs(ctx, 10); err != nil {
			t.Fatalf("MaterializePendingSettlementAttemptOutputs: %v", err)
		}
		var provider, quarantined int64
		var usageSource string
		if err := store.db.QueryRow(`SELECT provider_credits, quarantined FROM ledger_request_credits WHERE request_id = ?`, row.RequestID).Scan(&provider, &quarantined); err != nil {
			t.Fatalf("query credit: %v", err)
		}
		if err := store.db.QueryRow(`SELECT usage_source FROM settlement_attempt_outputs WHERE request_id = ?`, row.RequestID).Scan(&usageSource); err != nil {
			t.Fatalf("query output: %v", err)
		}
		if provider != 0 || quarantined != 1 || usageSource != UsageSourceByteEstimated {
			t.Fatalf("observe route snapshot leaked credits: provider=%d quarantined=%d usage_source=%q", provider, quarantined, usageSource)
		}
	})

	// 2. Recovery over an observe-mode route snapshot must quarantine even if output says coordinator_observed.
	t.Run("recovery_observe_snapshot_quarantined", func(t *testing.T) {
		recReqStore, recStore := newRequestAndBillingStores(t)
		recIn, recRow := testHotPathInput(t, recStore)
		recIn.ProviderRuntimeSource = "llamacpp_loopback"
		if err := recStore.WriteRequestLogWithIdentity(ctx, recReqStore, recRow, recIn); err != nil {
			t.Fatalf("WriteRequestLogWithIdentity: %v", err)
		}
		id := SettlementReceiptIdentity{
			AccountScope: scope,
			RequestID:    recIn.RequestID,
			AttemptN:     int64(recIn.AttemptN),
			ProviderID:   recIn.ProviderID,
		}
		keyID, _ := ReceiptKeyID(pub)
		nowMS := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
		if _, err := recStore.InsertRouteSnapshot(ctx, RouteSnapshot{
			AccountScope:                       id.AccountScope,
			RequestID:                          id.RequestID,
			AttemptN:                           id.AttemptN,
			ProviderID:                         id.ProviderID,
			PaidEntrypoint:                     PaidEntrypointCoordinatorBuyerChat,
			ProviderReceiptKeyID:               keyID,
			ProviderReceiptKeySource:           "auth_session",
			ModelID:                            "model-a",
			ProviderReportedModelHash:          modelHash,
			ProviderReportedModelHashAlgorithm: modelidentity.GGUFFileV1,
			ExpectedCatalogModelHash:           modelHash,
			ExpectedCatalogModelHashAlgorithm:  modelidentity.GGUFFileV1,
			CatalogID:                          "test-cat",
			CatalogBodyDigest:                  strings.Repeat("b", 64),
			CatalogSignatureKeyID:              "k1",
			CatalogSignaturePubkeyFingerprint:  "ed25519-sha256:" + strings.Repeat("5", 64),
			CatalogExpiresAtUnixMS:             nowMS + 3600*1000,
			Spec008HashStatus:                  "hash_verified",
			RouteSnapshotPolicyVersion:         RouteSnapshotPolicyVersion,
			RouteSnapshotMode:                  RouteSnapshotModeObserve,
			PromptHash:                         strings.Repeat("d", 64),
			PromptHashBasis:                    PromptHashBasisCoordinatorV1,
			RouteDecisionTSUnixMS:              nowMS,
			RequestStartTSUnixMS:               nowMS,
			PendingDeadlineSeconds:             300,
			ArtifactFeedSHA256:                 strings.Repeat("e", 64),
			ArtifactID:                         "gguf-q4",
			ArtifactHash:                       modelHash,
			ArtifactHashAlgorithm:              modelidentity.GGUFFileV1,
			ArtifactFeedSignerKeyID:            "feed-signer-1",
			ArtifactCandidateCatalogSHA256:     strings.Repeat("f", 64),
		}); err != nil {
			t.Fatalf("InsertRouteSnapshot: %v", err)
		}
		if _, err := recStore.InsertSettlementAttemptOutput(ctx, SettlementAttemptOutput{
			AccountScope:          scope,
			RequestID:             recIn.RequestID,
			AttemptN:              id.AttemptN,
			ProviderID:            recIn.ProviderID,
			Output:                SettlementOutput{Content: "hi", OutputPrefixStartByte: 0, OutputPrefixEndByte: 2, TerminalState: TerminalStateNormalDone},
			OutputAvailable:       true,
			UsageSource:           UsageSourceCoordinatorObserved,
			TerminalStateTSUnixMS: nowMS + 50,
			Usage: SettlementUsage{
				BillableInputTokens:  *recIn.PromptTokens,
				BillableOutputTokens: *recIn.CompletionTokens,
				DeliveredOutputBytes: 2,
				ObservedInputTokens:  *recIn.PromptTokens,
				ObservedOutputTokens: *recIn.CompletionTokens,
			},
		}); err != nil {
			t.Fatalf("InsertSettlementAttemptOutput: %v", err)
		}
		if err := recStore.RecoverLedger(ctx, RecoverInput{
			ScanFrom: recRow.TSUtc.Add(-time.Minute),
			ScanTo:   recRow.TSUtc.Add(time.Minute),
			Source:   "startup_scan",
		}); err != nil {
			t.Fatalf("RecoverLedger: %v", err)
		}
		var provider, quarantined int64
		var reason *string
		if err := recStore.db.QueryRow(`SELECT provider_credits, quarantined, quarantine_reason FROM ledger_request_credits WHERE request_id = ?`, recIn.RequestID).Scan(&provider, &quarantined, &reason); err != nil {
			t.Fatalf("query recovered: %v", err)
		}
		if provider != 0 || quarantined != 1 || reason == nil || *reason != LoopbackRuntimeNotSettlementEligible {
			t.Fatalf("expected quarantined recovery for observe snapshot, got provider=%d quarantined=%d reason=%v", provider, quarantined, reason)
		}
	})
}

func TestWriteHotPathAndRecovery_VerifiedNVIDIALoopback_VLLMAndSGLangSafetensors(t *testing.T) {
	ctx := context.Background()
	for _, runtimeSource := range []string{"vllm_loopback", "sglang_loopback"} {
		t.Run(runtimeSource, func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)

			pub, priv, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatalf("GenerateKey: %v", err)
			}
			modelHash := strings.Repeat("b", 64)
			input, row := testHotPathInput(t, store)
			input.ProviderRuntimeSource = runtimeSource
			scope := AccountScopeForSettlement("")
			id := SettlementReceiptIdentity{
				AccountScope: scope,
				RequestID:    input.RequestID,
				AttemptN:     int64(input.AttemptN),
				ProviderID:   input.ProviderID,
			}

			// Insert an enforce-mode SafetensorsManifestV1 route snapshot.
			keyID, err := ReceiptKeyID(pub)
			if err != nil {
				t.Fatalf("ReceiptKeyID: %v", err)
			}
			nowMS := time.Now().UTC().UnixMilli()
			sessionID := "sess-cuda-1"
			generationID := "gen-cuda-1"
			snap := RouteSnapshot{
				AccountScope:                       scope,
				RequestID:                          id.RequestID,
				AttemptN:                           id.AttemptN,
				ProviderID:                         id.ProviderID,
				ProviderSessionID:                  &sessionID,
				ProviderGenerationID:               &generationID,
				PaidEntrypoint:                     PaidEntrypointCoordinatorBuyerChat,
				ProviderReceiptKeyID:               keyID,
				ProviderReceiptKeySource:           "auth_session",
				ModelID:                            input.Model,
				ProviderReportedModelHash:          modelHash,
				ProviderReportedModelHashAlgorithm: modelidentity.SafetensorsManifestV1,
				ExpectedCatalogModelHash:           modelHash,
				ExpectedCatalogModelHashAlgorithm:  modelidentity.SafetensorsManifestV1,
				CatalogID:                          "cat-v2",
				CatalogBodyDigest:                  strings.Repeat("b", 64),
				CatalogSignatureKeyID:              "k1",
				CatalogSignaturePubkeyFingerprint:  "ed25519-sha256:" + strings.Repeat("5", 64),
				CatalogExpiresAtUnixMS:             nowMS + 3600*1000,
				Spec008HashStatus:                  "hash_verified",
				RouteSnapshotPolicyVersion:         RouteSnapshotPolicyVersion,
				RouteSnapshotMode:                  RouteSnapshotModeEnforce,
				PromptHash:                         strings.Repeat("d", 64),
				PromptHashBasis:                    PromptHashBasisCoordinatorV1,
				RouteDecisionTSUnixMS:              nowMS,
				RequestStartTSUnixMS:               nowMS,
				PendingDeadlineSeconds:             300,
				ArtifactFeedSHA256:                 strings.Repeat("e", 64),
				ArtifactID:                         "fp8-vllm",
				ArtifactHash:                       modelHash,
				ArtifactHashAlgorithm:              modelidentity.SafetensorsManifestV1,
				ArtifactFeedSignerKeyID:            "feed-signer-1",
				ArtifactCandidateCatalogSHA256:     strings.Repeat("f", 64),
			}
			routeDigest, err := store.InsertRouteSnapshot(ctx, snap)
			if err != nil {
				t.Fatalf("InsertRouteSnapshot: %v", err)
			}

			promptN, compN := *input.PromptTokens, *input.CompletionTokens
			content := "hello from cuda"
			output := SettlementOutput{Content: content, OutputPrefixStartByte: 0, OutputPrefixEndByte: int64(len(content)), TerminalState: TerminalStateNormalDone}
			outputHash, _, err := jcs.CanonicalSHA256Hex(output.Value())
			if err != nil {
				t.Fatalf("CanonicalSHA256Hex(output): %v", err)
			}
			termTS := nowMS + 100
			header := signTestV04ReceiptHeader(t, priv, map[string]any{
				"account_scope":                 scope,
				"attempt_n":                     id.AttemptN,
				"catalog_body_digest":           snap.CatalogBodyDigest,
				"catalog_id":                    snap.CatalogID,
				"expected_catalog_model_hash":   modelHash,
				"issued_at_unix_ms":             termTS,
				"model_hash":                    modelHash,
				"model_id":                      snap.ModelID,
				"output_hash":                   outputHash,
				"output_prefix_end_byte":        output.OutputPrefixEndByte,
				"output_prefix_start_byte":      output.OutputPrefixStartByte,
				"prompt_hash":                   snap.PromptHash,
				"provider_id":                   snap.ProviderID,
				"provider_receipt_key_id":       snap.ProviderReceiptKeyID,
				"receipt_version":               "4",
				"request_id":                    snap.RequestID,
				"route_snapshot_digest":         routeDigest,
				"route_snapshot_mode":           RouteSnapshotModeEnforce,
				"route_snapshot_policy_version": snap.RouteSnapshotPolicyVersion,
				"signature_key_alg":             "Ed25519",
				"terminal_state":                TerminalStateNormalDone,
				"terminal_state_ts_unix_ms":     termTS,
				"usage": SettlementUsage{
					BillableInputTokens:  promptN,
					BillableOutputTokens: compN,
					DeliveredOutputBytes: int64(len(content)),
					ObservedInputTokens:  promptN,
					ObservedOutputTokens: compN,
				}.Value(),
			})

			input.SettlementPolicyMode = RouteSnapshotModeEnforce
			input.SettlementPolicyVersion = RouteSnapshotPolicyVersion
			input.VerifiedNVIDIALoopback = true
			input.VerifiedNVIDIALoopbackAccountScope = scope
			input.VerifiedNVIDIALoopbackRouteDigest = routeDigest
			input.VerifiedNVIDIALoopbackReceipt = header
			input.VerifiedNVIDIALoopbackReceiptPubkey = pub
			input.SettlementAttemptOutput = &SettlementAttemptOutput{
				AccountScope:          scope,
				RequestID:             id.RequestID,
				AttemptN:              id.AttemptN,
				ProviderID:            id.ProviderID,
				Output:                output,
				OutputAvailable:       true,
				UsageSource:           UsageSourceCoordinatorObserved,
				TerminalStateTSUnixMS: termTS,
				Usage: SettlementUsage{
					BillableInputTokens:  promptN,
					BillableOutputTokens: compN,
					DeliveredOutputBytes: int64(len(content)),
					ObservedInputTokens:  promptN,
					ObservedOutputTokens: compN,
				},
			}
			if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
				t.Fatalf("WriteHotPath(%s): %v", runtimeSource, err)
			}
			var provCredits, quarantined int64
			if err := store.db.QueryRow(`SELECT provider_credits, quarantined FROM ledger_request_credits WHERE request_id = ?`, id.RequestID).Scan(&provCredits, &quarantined); err != nil {
				t.Fatalf("query credit: %v", err)
			}
			if provCredits <= 0 || quarantined != 0 {
				t.Fatalf("%s SafetensorsManifestV1 must settle non-quarantined, got provider_credits=%d quarantined=%d", runtimeSource, provCredits, quarantined)
			}

			// Recovery path for the same runtimeSource + SafetensorsManifestV1.
			recReqStore, recStore := newRequestAndBillingStores(t)
			recIn, recRow := testHotPathInput(t, recStore)
			recIn.ProviderRuntimeSource = runtimeSource
			recID := SettlementReceiptIdentity{
				AccountScope: scope,
				RequestID:    recIn.RequestID,
				AttemptN:     int64(recIn.AttemptN),
				ProviderID:   recIn.ProviderID,
			}
			recSnap := snap
			recSnap.RequestID = recID.RequestID
			recSnap.ProviderID = recID.ProviderID
			recSnap.ModelID = recIn.Model
			if _, err := recStore.InsertRouteSnapshot(ctx, recSnap); err != nil {
				t.Fatalf("InsertRouteSnapshot(rec): %v", err)
			}
			if err := recStore.WriteRequestLogWithIdentity(ctx, recReqStore, recRow, recIn); err != nil {
				t.Fatalf("WriteRequestLogWithIdentity: %v", err)
			}
			if _, err := recStore.InsertSettlementAttemptOutput(ctx, SettlementAttemptOutput{
				AccountScope:          scope,
				RequestID:             recID.RequestID,
				AttemptN:              recID.AttemptN,
				ProviderID:            recID.ProviderID,
				Output:                output,
				OutputAvailable:       true,
				UsageSource:           UsageSourceCoordinatorObserved,
				TerminalStateTSUnixMS: termTS,
				Usage: SettlementUsage{
					BillableInputTokens:  *recIn.PromptTokens,
					BillableOutputTokens: *recIn.CompletionTokens,
					DeliveredOutputBytes: int64(len(content)),
					ObservedInputTokens:  *recIn.PromptTokens,
					ObservedOutputTokens: *recIn.CompletionTokens,
				},
			}); err != nil {
				t.Fatalf("InsertSettlementAttemptOutput: %v", err)
			}
			if err := recStore.RecoverLedger(ctx, RecoverInput{
				ScanFrom: recRow.TSUtc.Add(-time.Minute),
				ScanTo:   recRow.TSUtc.Add(time.Minute),
				Source:   "startup_scan",
			}); err != nil {
				t.Fatalf("RecoverLedger(%s): %v", runtimeSource, err)
			}
			if err := recStore.db.QueryRow(`SELECT provider_credits, quarantined FROM ledger_request_credits WHERE request_id = ?`, recID.RequestID).Scan(&provCredits, &quarantined); err != nil {
				t.Fatalf("query recovered: %v", err)
			}
			if provCredits <= 0 || quarantined != 0 {
				t.Fatalf("recovery(%s SafetensorsManifestV1) must settle non-quarantined, got provider_credits=%d quarantined=%d", runtimeSource, provCredits, quarantined)
			}
		})
	}

	// Negative: vllm_loopback paired with GGUFFileV1 must fail closed.
	if VerifiedNVIDIALoopbackRuntimeAllowsAlgorithm("vllm_loopback", modelidentity.GGUFFileV1) {
		t.Fatal("vllm_loopback must not allow GGUFFileV1")
	}
	if VerifiedNVIDIALoopbackRuntimeAllowsAlgorithm("sglang_loopback", modelidentity.SnapshotManifestV1) {
		t.Fatal("sglang_loopback must not allow Apple MLX SnapshotManifestV1")
	}
	if !VerifiedNVIDIALoopbackRuntimeAllowsAlgorithm("llamacpp_loopback", modelidentity.GGUFSplitManifestV1) {
		t.Fatal("llamacpp_loopback must allow GGUFSplitManifestV1")
	}
}

func TestResolveBillingModelKeyAndRateForArtifact(t *testing.T) {
	rateCard := map[string]RateCardEntry{
		"org/canonical-70b": {PromptCreditsPerMtok: 500000, CompletionCreditsPerMtok: 1500000},
		"default":           {PromptCreditsPerMtok: 10000, CompletionCreditsPerMtok: 20000},
	}
	if got := ResolveBillingModelKey("org/canonical-70b", "some-mirror/Custom-70B-FP8-Weird-Name"); got != "org/canonical-70b" {
		t.Fatalf("ResolveBillingModelKey = %q, want org/canonical-70b", got)
	}
	if got := RateForArtifact(rateCard, "org/canonical-70b", "some-mirror/Custom-70B-FP8-Weird-Name"); got.PromptCreditsPerMtok != 500000 {
		t.Fatalf("RateForArtifact = %+v, want 500000 prompt rate", got)
	}
	// Fallback to NormalizeModelKey when no verified artifact model_key is present.
	if got := RateForArtifact(rateCard, "", "some-mirror/Custom-70B-FP8-Weird-Name"); got.PromptCreditsPerMtok != 10000 {
		t.Fatalf("RateForArtifact(fallback) = %+v, want default 10000 prompt rate", got)
	}
}
