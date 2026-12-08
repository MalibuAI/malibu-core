package billing

import (
	"context"
	"crypto/ed25519"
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
			in.VerifiedNVIDIALoopback = true
		},
		"wrong_runtime_source_ollama": func(in *HotPathInput) {
			in.ProviderRuntimeSource = "ollama_loopback"
			in.VerifiedNVIDIALoopback = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			input, row := testHotPathInput(t, store)
			input.ProviderRuntimeSource = "llamacpp_loopback"
			mutate(&input)
			if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
				t.Fatalf("WriteHotPath: %v", err)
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
		})
	}
}
