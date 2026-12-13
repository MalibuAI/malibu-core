package buyer

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/sourceevidence"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
	"github.com/augstar/macprovider-ehbp"
)

const (
	ehbpWSRequestPrefix        = "ehbp1:"
	ehbpWSContinuationPrefix   = "ehbp1c:"
	ehbpWSErrorKeyMismatch     = "error_ehbp_key_mismatch"
	ehbpSettlementOutputPrefix = "ehbp-output-sha256:"
	ehbpModelHeader            = "X-Malibu-Model"
	ehbpKeyIDHeader            = "X-Malibu-EHBP-Key-ID"
	ehbpFamilyHeader           = "X-Malibu-EHBP-Family"
	ehbpBoundaryHeader         = "X-Malibu-EHBP-Boundary"
)

type ehbpBillingBounds struct {
	InputTokenUpperBound int64
	MaxOutputTokens      int64
}

type ehbpKeyJSONResponse struct {
	KeyID        string `json:"key_id"`
	ConfigBase64 string `json:"config_base64"`
	ConfigHex    string `json:"config_hex"`
	ModelID      string `json:"model_id,omitempty"`
	KEM          string `json:"kem"`
	KDF          string `json:"kdf"`
	AEAD         string `json:"aead"`
	Boundary     string `json:"boundary"`
}

func (s *Server) handleEHBPWellKnownKeys(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "ehbp_keys_unavailable", "Provider pool is unavailable")
		return
	}
	owned, ownErr := s.buyerOwnedProviders(r.Context())
	if ownErr != nil {
		writeError(w, http.StatusServiceUnavailable, "ehbp_keys_unavailable", "Unable to evaluate provider ownership")
		return
	}
	modelID := ehbpRequestedModel(r)
	excludeKeyID := strings.TrimSpace(r.URL.Query().Get("exclude_key_id"))
	provider, ok := s.pool.ResolveListingEHBPProviderExcluding(modelID, owned, excludeKeyID)
	if !ok {
		writeError(w, http.StatusNotFound, "ehbp_keys_unavailable", "No EHBP-capable provider is currently available")
		return
	}
	w.Header().Set("Content-Type", ehbp.KeysMediaType)
	w.Header().Set(ehbpKeyIDHeader, provider.EHBPKeyID)
	w.Header().Set(ehbpBoundaryHeader, "provider")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(provider.EHBPKeyConfig)
}

func (s *Server) handleEHBPKeysJSON(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.serveEHBPKeysJSON(w, r)
}

func (s *Server) handleInternalEHBPKeys(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.internalBearerAuthorizedFull(r.Header, r.RemoteAddr, r.URL.Path) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Internal EHBP keys require coordinator authorization")
		return
	}
	s.serveEHBPKeysJSON(w, r)
}

func (s *Server) serveEHBPKeysJSON(w http.ResponseWriter, r *http.Request) {
	if s.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "ehbp_keys_unavailable", "Provider pool is unavailable")
		return
	}
	owned, ownErr := s.buyerOwnedProviders(r.Context())
	if ownErr != nil {
		writeError(w, http.StatusServiceUnavailable, "ehbp_keys_unavailable", "Unable to evaluate provider ownership")
		return
	}
	modelID := ehbpRequestedModel(r)
	requestedKeyID := strings.TrimSpace(r.URL.Query().Get("key_id"))
	if requestedKeyID == "" {
		requestedKeyID = strings.TrimSpace(r.Header.Get(ehbpKeyIDHeader))
	}
	excludeKeyID := strings.TrimSpace(r.URL.Query().Get("exclude_key_id"))
	var (
		provider pool.Provider
		ok       bool
	)
	if requestedKeyID != "" {
		provider, ok, _ = s.pool.ResolveEHBPProviderExcluding(modelID, requestedKeyID, owned)
	} else {
		provider, ok = s.pool.ResolveListingEHBPProviderExcluding(modelID, owned, excludeKeyID)
	}
	if !ok {
		writeError(w, http.StatusNotFound, "ehbp_keys_unavailable", "No EHBP-capable provider is currently available")
		return
	}
	effectiveModel := provider.ServedModelID
	if effectiveModel == "" {
		effectiveModel = provider.ModelID
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(ehbpKeyIDHeader, provider.EHBPKeyID)
	w.Header().Set(ehbpBoundaryHeader, "provider")
	_ = json.NewEncoder(w).Encode(ehbpKeyJSONResponse{
		KeyID:        provider.EHBPKeyID,
		ConfigBase64: base64.StdEncoding.EncodeToString(provider.EHBPKeyConfig),
		ConfigHex:    hex.EncodeToString(provider.EHBPKeyConfig),
		ModelID:      effectiveModel,
		KEM:          "DHKEM(X25519, HKDF-SHA256)",
		KDF:          "HKDF-SHA256",
		AEAD:         "AES-256-GCM",
		Boundary:     "provider",
	})
}

func ehbpRequestedModel(r *http.Request) string {
	if m := strings.TrimSpace(r.Header.Get(ehbpModelHeader)); m != "" {
		return m
	}
	if m := strings.TrimSpace(r.URL.Query().Get("model")); m != "" {
		return m
	}
	return strings.TrimSpace(r.Header.Get("X-MacProvider-Model"))
}

func (s *Server) handleEHBPChat(w http.ResponseWriter, r *http.Request, state *forwardState, rec *billingRecorder) {
	w.Header().Set("Cache-Control", "no-store")
	encapBytes, present, err := ehbp.ValidateEncapsulatedKeyHeader(r.Header)
	if err != nil || !present {
		rec.logBuyerFailure(http.StatusBadRequest, "Invalid Ehbp-Encapsulated-Key header")
		writeError(w, http.StatusBadRequest, "invalid_ehbp_encapsulated_key", "Invalid Ehbp-Encapsulated-Key header")
		return
	}
	if !contentEncodingSupported(r.Header.Values("Content-Encoding")) {
		msg := "v0.1.0 accepts `Content-Encoding: identity` or no `Content-Encoding` header."
		rec.logBuyerFailure(http.StatusUnsupportedMediaType, msg)
		writeErrorWithParam(w, http.StatusUnsupportedMediaType, "request_content_encoding_unsupported", msg, "Content-Encoding")
		return
	}
	maxEncryptedBytes := s.maxChatBodyBytes*2 + 4096
	if maxEncryptedBytes < 256*1024 {
		maxEncryptedBytes = 256 * 1024
	}
	if maxEncryptedBytes > int64(ehbp.MaxChunkBytes) {
		maxEncryptedBytes = int64(ehbp.MaxChunkBytes)
	}
	encryptedBody, err := io.ReadAll(io.LimitReader(r.Body, maxEncryptedBytes+1))
	if err != nil || len(encryptedBody) == 0 {
		rec.logBuyerFailure(http.StatusBadRequest, "Could not read encrypted EHBP request body")
		writeError(w, http.StatusBadRequest, "invalid_request", "Could not read encrypted EHBP request body")
		return
	}
	if int64(len(encryptedBody)) > maxEncryptedBytes {
		rec.logBuyerFailure(http.StatusRequestEntityTooLarge, "Encrypted EHBP request body too large")
		writeError(w, http.StatusRequestEntityTooLarge, "request_body_too_large", "Encrypted EHBP request body too large")
		return
	}

	family := strings.TrimSpace(r.Header.Get(ehbpFamilyHeader))
	if family == "" {
		family = "chat_completions"
	}
	switch family {
	case "chat_completions", "responses", "messages":
	default:
		rec.logBuyerFailure(http.StatusBadRequest, "Unsupported EHBP endpoint family")
		writeError(w, http.StatusBadRequest, "invalid_ehbp_family", "Unsupported EHBP endpoint family")
		return
	}

	if s.pool == nil || s.relay == nil {
		rec.logBuyerFailure(http.StatusServiceUnavailable, "EHBP relay is unavailable")
		writeError(w, http.StatusServiceUnavailable, "ehbp_unavailable", "EHBP relay is unavailable")
		return
	}

	modelID := ehbpRequestedModel(r)
	if strings.TrimSpace(r.Header.Get("X-MacProvider-Pool")) != "" || strings.HasPrefix(strings.ToLower(modelID), "pool/") {
		rec.logBuyerFailure(http.StatusBadRequest, "Trusted pool routing is not supported with EHBP")
		writeError(w, http.StatusBadRequest, "ehbp_pool_unsupported", "Trusted pool routing is not supported with EHBP")
		return
	}
	requestedKeyID := strings.TrimSpace(r.Header.Get(ehbpKeyIDHeader))
	if requestedKeyID == "" {
		rec.logBuyerFailure(http.StatusUnprocessableEntity, "ehbp key_id header is required")
		ehbp.WriteProblemKeyConfig(w, "X-Malibu-EHBP-Key-ID header is required")
		return
	}
	owned, ownershipErr := s.buyerOwnedProviders(r.Context())
	if ownershipErr != nil {
		routeErr := buyerRouteError(ownershipErr, state)
		rec.logBuyerFailure(routeErr.status, routeErr.message)
		writeRouteError(w, routeErr)
		return
	}

	provider, found, keyMismatch := s.pool.ResolveEHBPProviderExcluding(modelID, requestedKeyID, owned)
	if keyMismatch {
		rec.logBuyerFailure(http.StatusUnprocessableEntity, "ehbp key configuration mismatch")
		ehbp.WriteProblemKeyConfig(w, "ehbp key configuration mismatch or rotated")
		return
	}
	if !found {
		if modelID != "" && !s.pool.ModelKnown(modelID) {
			rec.logNoDispatchClosure(sourceevidence.TerminalModelNotFound, http.StatusNotFound, "No provider has advertised the requested model")
			s.recordBuyerFunnelRejection(r.Context(), http.StatusNotFound, "model_not_found", modelID)
			writeError(w, http.StatusNotFound, "model_not_found", "No provider has advertised the requested model")
			return
		}
		rec.logBuyerFailure(http.StatusServiceUnavailable, "No eligible EHBP provider available")
		writeError(w, http.StatusServiceUnavailable, "ehbp_provider_unavailable", "No eligible EHBP provider available")
		return
	}

	streamHint := strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Malibu-Stream")), "true") ||
		strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	effectiveModel := provider.ServedModelID
	if effectiveModel == "" {
		effectiveModel = provider.ModelID
	}
	rec.setModel(effectiveModel)
	rec.setStream(streamHint)

	state.provider = provider
	s.noteProviderAcceptedRequest(state)
	if !state.slotConsumedOnAccept {
		rec.logBuyerFailure(http.StatusServiceUnavailable, "Selected EHBP provider has no free capacity")
		writeError(w, http.StatusServiceUnavailable, "ehbp_capacity_exhausted", "Selected EHBP provider has no free capacity")
		return
	}
	releaseSlot := func() {
		s.restoreConsumedForwardedSlot(state)
	}
	defer releaseSlot()

	dispatchCtx, cancel := context.WithTimeout(r.Context(), s.requestTimeout)
	defer cancel()
	outputCap := int64(4096)
	if limit, ok, err := effectiveMaxOutputTokens(r.Header); err == nil && ok && limit > 0 {
		outputCap = int64(limit)
		dispatchCtx = providerws.ContextWithMaxOutputTokens(dispatchCtx, limit)
	}
	inputBound := max(int64(len(encryptedBody)/2), 512)
	promptEstimate := max(int64(len(encryptedBody)/4), 256)
	if promptEstimate > inputBound {
		promptEstimate = inputBound
	}
	rec.ehbpBounds = &ehbpBillingBounds{
		InputTokenUpperBound: inputBound,
		MaxOutputTokens:      outputCap,
	}

	state.routingDone = s.now()
	w.Header().Set("X-MacProvider-Internal-Request-ID", rec.requestID)
	wireBody := fmt.Sprintf("%s%s:%s:%s", ehbpWSRequestPrefix, hex.EncodeToString(encapBytes), family, base64.StdEncoding.EncodeToString(encryptedBody))
	rec.beginDispatchAttempt()
	settlementMetadata, snapErr := rec.recordRouteSnapshot(encryptedBody, provider)
	if snapErr != nil {
		w.Header().Set(settlementNoPriorDispatchHeader, "1")
		writeRouteSnapshotError(w, rec, snapErr)
		return
	}
	if !prepareStreamingSettlementFinality(w.Header(), rec, settlementMetadata != nil) && settlementMetadata != nil {
		declareInternalSettlementOutcomeTrailers(w.Header(), rec)
	}
	rec.markProviderDispatched()

	ehbpCtx := providerws.WithEHBPEncoding(dispatchCtx)
	var relayStream *providerws.RelayStream
	if settlementMetadata != nil && s.settlementRelay != nil {
		relayStream, err = s.settlementRelay(ehbpCtx, provider, rec.requestID, []byte(wireBody), true, settlementMetadata)
	} else {
		relayStream, err = s.relay(ehbpCtx, provider, rec.requestID, []byte(wireBody), true)
	}
	if err != nil {
		w.Header().Set(settlementNoPriorDispatchHeader, "1")
		_ = rec.logProviderRow(provider, http.StatusBadGateway, nil, nil, "EHBP dispatch failed", "ehbp_dispatch_failed", 0)
		writeError(w, http.StatusBadGateway, "ehbp_dispatch_failed", "EHBP dispatch failed")
		return
	}

	declareNonStreamingSettlementTrailers(w.Header(), rec)
	w.Header().Add("Trailer", "X-Malibu-Usage-Prompt-Tokens")
	w.Header().Add("Trailer", "X-Malibu-Usage-Completion-Tokens")

	flusher, _ := w.(http.Flusher)
	wroteHeader := false
	var bytesRelayed int64
	ehbpOutputHasher := sha256.New()
	startedAt := s.now().UTC()
	emitChunk := func(raw string) error {
		var frameBytes []byte
		if !wroteHeader {
			if !strings.HasPrefix(raw, ehbpWSRequestPrefix) {
				return fmt.Errorf("missing ehbp response nonce prefix")
			}
			rest := strings.TrimPrefix(raw, ehbpWSRequestPrefix)
			colon := strings.IndexByte(rest, ':')
			if colon <= 0 {
				return fmt.Errorf("malformed ehbp first chunk")
			}
			nonceHex := rest[:colon]
			nonceRaw, err := hex.DecodeString(nonceHex)
			if err != nil || len(nonceRaw) != ehbp.ResponseNonceLength {
				return fmt.Errorf("invalid ehbp response nonce")
			}
			frameBytes, err = base64.StdEncoding.DecodeString(rest[colon+1:])
			if err != nil || len(frameBytes) == 0 {
				return fmt.Errorf("invalid ehbp frame base64")
			}
			w.Header().Set(ehbp.ResponseNonceHeader, nonceHex)
			w.Header().Set(ehbpKeyIDHeader, provider.EHBPKeyID)
			w.Header().Set(ehbpBoundaryHeader, "provider")
			if streamHint {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Accel-Buffering", "no")
			} else {
				w.Header().Set("Content-Type", "application/json")
			}
			w.WriteHeader(http.StatusOK)
			wroteHeader = true
		} else {
			if !strings.HasPrefix(raw, ehbpWSContinuationPrefix) {
				return fmt.Errorf("malformed ehbp continuation chunk")
			}
			var err error
			frameBytes, err = base64.StdEncoding.DecodeString(strings.TrimPrefix(raw, ehbpWSContinuationPrefix))
			if err != nil || len(frameBytes) == 0 {
				return fmt.Errorf("invalid ehbp continuation frame base64")
			}
		}
		if _, err := w.Write(frameBytes); err != nil {
			return err
		}
		_, _ = ehbpOutputHasher.Write(frameBytes)
		bytesRelayed += int64(len(frameBytes))
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	ehbpOutputContent := func() string {
		if bytesRelayed == 0 {
			return ""
		}
		return ehbpSettlementOutputPrefix + hex.EncodeToString(ehbpOutputHasher.Sum(nil))
	}

	resolveTerminalTS := func(providerTS int64) int64 {
		now := s.now().UTC()
		if ts, ok := trustedProviderTerminalStateTSInt(providerTS, startedAt, now); ok {
			return ts
		}
		return now.UnixMilli()
	}

	estCompFromRelayed := func() int64 {
		if bytesRelayed <= 0 || outputCap <= 0 {
			return 0
		}
		est := bytesRelayed / 4
		if est > outputCap {
			est = outputCap
		}
		return est
	}

	recordTerminalRow := func(status int, pTok, cTok *int64, errMsg, errCode, faultFlag, termState, receipt string, terminalTS int64) {
		output := settlementOutputForContentAt(ehbpOutputContent(), nil, nil, termState, terminalTS)
		receiptState, _, logErr := func() (billing.SettlementReceiptState, bool, error) {
			err := rec.withPendingReceipt(provider, receipt, func() error {
				return rec.recordRow(provider.AssignedID, provider.ProviderID, provider.RuntimeSource, status, pTok, nil, cTok, errMsg, errCode, 0, cTok, faultFlag, output)
			})
			if err != nil {
				return billing.SettlementReceiptState{}, false, err
			}
			return rec.ingestSettlementReceipt(provider, receipt)
		}()
		if logErr != nil {
			s.log.Warn().Err(logErr).Str("request_id", rec.requestID).Msg("ehbp settlement log failed")
			if wroteHeader {
				setSettlementRecordFailedFinality(w.Header(), rec)
			}
			return
		}
		if wroteHeader {
			setInternalSettlementOutcomeHeaders(w.Header(), rec, receiptState)
		}
	}

	drainRemaining := func() error {
		for chunk := range relayStream.Chunks {
			if err := emitChunk(chunk.Data); err != nil {
				return err
			}
		}
		return nil
	}

	chunksChan := relayStream.Chunks
	buyerGone := func() {
		relayStream.Cancel("buyer_disconnected")
		cancelEnd, gotCancel := relayStream.AwaitCancelTerminal(providerws.CancelTerminalWait)
		releaseSlot()
		terminalTS := resolveTerminalTS(0)
		if gotCancel && cancelEnd.Status == "cancelled" {
			terminalTS = resolveTerminalTS(cancelEnd.TerminalStateTSUnixMS)
		}
		// F1/F2: on EHBP buyer cancel, in-flight ciphertext frames can race the
		// cancel signal so provider and coordinator may hash different frame
		// prefixes. Omit the provider's cancel receipt (avoiding false
		// output_hash_mismatch quarantine) and settle conservatively: adopt
		// cancel usage only when Status == "cancelled", capped at the delivered
		// ciphertext estimate (estCompFromRelayed).
		if !wroteHeader {
			clearNegotiatedSettlementFinality(w.Header(), rec)
			p, c := promptEstimate, int64(0)
			recordTerminalRow(http.StatusRequestTimeout, &p, &c, "Buyer disconnected before EHBP response", "buyer_disconnected", billing.FaultNone, billing.TerminalStateBuyerCancel, "", terminalTS)
		} else {
			p := promptEstimate
			c := int64(0)
			if gotCancel && cancelEnd.Status == "cancelled" && len(cancelEnd.Usage) > 0 {
				var parsedUsage struct {
					PromptTokens     int64 `json:"prompt_tokens"`
					CompletionTokens int64 `json:"completion_tokens"`
				}
				if json.Unmarshal(cancelEnd.Usage, &parsedUsage) == nil {
					if parsedUsage.PromptTokens >= 0 && parsedUsage.PromptTokens <= inputBound {
						p = parsedUsage.PromptTokens
					}
					if parsedUsage.CompletionTokens >= 0 {
						c = min(parsedUsage.CompletionTokens, estCompFromRelayed())
					}
				}
			}
			recordTerminalRow(http.StatusOK, &p, &c, "Buyer disconnected during EHBP stream", "buyer_disconnected", billing.FaultNone, billing.TerminalStateBuyerCancel, "", terminalTS)
		}
	}
	for {
		select {
		case chunk, ok := <-chunksChan:
			if !ok {
				chunksChan = nil
				continue
			}
			if err := emitChunk(chunk.Data); err != nil {
				relayStream.Cancel("ehbp_invalid_response_frame")
				releaseSlot()
				if !wroteHeader {
					clearNegotiatedSettlementFinality(w.Header(), rec)
					w.Header().Set(settlementNoPriorDispatchHeader, "1")
					_ = rec.logProviderRow(provider, http.StatusBadGateway, nil, nil, "Invalid encrypted response frame", "ehbp_invalid_response", 0)
					writeError(w, http.StatusBadGateway, "ehbp_invalid_response", "Invalid encrypted response frame")
				} else if r.Context().Err() != nil {
					buyerGone()
				} else {
					p, c := promptEstimate, int64(0)
					recordTerminalRow(http.StatusOK, &p, &c, "Invalid encrypted response frame mid-stream", "ehbp_invalid_response", billing.FaultBreakerQualifying, billing.TerminalStateProviderError, "", resolveTerminalTS(0))
				}
				return
			}
		case streamErr := <-relayStream.Errors:
			// A buyer disconnect makes the relay emit ErrRelayClosed on Errors at the same
			// moment r.Context() is done; select picks either, so never charge it to the provider.
			if r.Context().Err() != nil {
				buyerGone()
				return
			}
			_ = drainRemaining()
			releaseSlot()
			if !wroteHeader {
				clearNegotiatedSettlementFinality(w.Header(), rec)
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				_ = rec.logProviderRow(provider, http.StatusBadGateway, nil, nil, "EHBP provider relay failed", "ehbp_relay_failed", 0)
				writeError(w, http.StatusBadGateway, "ehbp_relay_failed", "EHBP provider relay failed")
			} else {
				_ = streamErr
				p, c := promptEstimate, int64(0)
				recordTerminalRow(http.StatusOK, &p, &c, "EHBP provider relay failed mid-stream", "ehbp_relay_failed", billing.FaultBreakerQualifying, billing.TerminalStateProviderError, "", resolveTerminalTS(0))
			}
			return
		case end := <-relayStream.Done:
			if drainErr := drainRemaining(); drainErr != nil {
				releaseSlot()
				if !wroteHeader {
					clearNegotiatedSettlementFinality(w.Header(), rec)
					w.Header().Set(settlementNoPriorDispatchHeader, "1")
					_ = rec.logProviderRow(provider, http.StatusBadGateway, nil, nil, "Invalid encrypted response frame", "ehbp_invalid_response", 0)
					writeError(w, http.StatusBadGateway, "ehbp_invalid_response", "Invalid encrypted response frame")
				} else {
					p, c := promptEstimate, int64(0)
					recordTerminalRow(http.StatusOK, &p, &c, "EHBP provider relay failed mid-stream", "ehbp_invalid_response", billing.FaultBreakerQualifying, billing.TerminalStateProviderError, "", resolveTerminalTS(end.TerminalStateTSUnixMS))
				}
				return
			}
			releaseSlot()
			if !wroteHeader {
				clearNegotiatedSettlementFinality(w.Header(), rec)
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				if end.Error == ehbpWSErrorKeyMismatch {
					_ = rec.logProviderRow(provider, http.StatusUnprocessableEntity, nil, nil, "ehbp key configuration mismatch", ehbpWSErrorKeyMismatch, 0)
					ehbp.WriteProblemKeyConfig(w, "ehbp key configuration mismatch")
					return
				}
				// Mirror the plaintext path's end-status classes (writeWSEndError) so a
				// buyer-caused or capacity outcome is not a retryable provider 502. Messages
				// stay fixed: provider error text may derive from decrypted plaintext.
				switch end.Status {
				case "error_context_exceeded":
					_ = rec.logProviderRow(provider, wsEndHTTPStatus(end.Status), nil, nil, "EHBP request exceeds model context", end.Status, 0)
					writeError(w, wsEndHTTPStatus(end.Status), "context_exceeds_capacity", "The request exceeds the model's context window")
					return
				case "error_queue_full":
					_ = rec.logProviderRow(provider, http.StatusServiceUnavailable, nil, nil, "Selected EHBP provider queue full", end.Status, 0)
					writeError(w, http.StatusServiceUnavailable, "ehbp_capacity_exhausted", "Selected EHBP provider has no free capacity")
					return
				}
				_ = rec.logProviderRow(provider, http.StatusBadGateway, nil, nil, "EHBP upstream failed before response", "ehbp_upstream_failed", 0)
				writeError(w, http.StatusBadGateway, "ehbp_upstream_failed", "EHBP upstream failed before response")
				return
			}
			termState := billing.TerminalStateNormalDone
			faultFlag := billing.FaultNone
			if end.Status != "complete" && end.Status != "" {
				termState = billing.TerminalStateProviderError
				faultFlag = billing.FaultBreakerQualifying
			}
			var promptTok, compTok *int64
			if termState == billing.TerminalStateNormalDone && len(end.Usage) > 0 {
				var parsedUsage struct {
					PromptTokens     int64 `json:"prompt_tokens"`
					CompletionTokens int64 `json:"completion_tokens"`
				}
				if err := json.Unmarshal(end.Usage, &parsedUsage); err == nil {
					p := parsedUsage.PromptTokens
					if p < 0 {
						p = 0
					}
					if p > inputBound {
						p = inputBound
					}
					c := parsedUsage.CompletionTokens
					if c < 0 {
						c = 0
					}
					if c > outputCap {
						c = outputCap
					}
					promptTok = &p
					compTok = &c
					w.Header().Set("X-Malibu-Usage-Prompt-Tokens", fmt.Sprintf("%d", p))
					w.Header().Set("X-Malibu-Usage-Completion-Tokens", fmt.Sprintf("%d", c))
				}
			}
			if promptTok == nil || compTok == nil {
				p := promptEstimate
				var c int64
				if termState == billing.TerminalStateNormalDone {
					c = estCompFromRelayed()
				}
				promptTok = &p
				compTok = &c
				w.Header().Set("X-Malibu-Usage-Prompt-Tokens", fmt.Sprintf("%d", p))
				w.Header().Set("X-Malibu-Usage-Completion-Tokens", fmt.Sprintf("%d", c))
			}
			recordTerminalRow(http.StatusOK, promptTok, compTok, "", "", faultFlag, termState, end.Receipt, resolveTerminalTS(end.TerminalStateTSUnixMS))
			return
		case <-r.Context().Done():
			buyerGone()
			return
		}
	}
}
