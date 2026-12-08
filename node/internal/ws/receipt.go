package ws

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/MalibuAI/malibu-core/node/internal/backend/llamaserver"
	"github.com/MalibuAI/malibu-core/node/internal/jcs"
)

// ReceiptKeyID returns the coordinator-compatible key identifier for an Ed25519
// receipt public key ("ed25519-sha256:<hex>").
func ReceiptKeyID(pubkey []byte) (string, error) {
	if len(pubkey) != ed25519.PublicKeySize {
		return "", fmt.Errorf("receipt pubkey length=%d want %d", len(pubkey), ed25519.PublicKeySize)
	}
	sum := sha256.Sum256(pubkey)
	return "ed25519-sha256:" + hex.EncodeToString(sum[:]), nil
}

func receiptAuthorized(key ed25519.PrivateKey, m *SettlementReceiptMetadata, requestID string, h Hello) bool {
	if len(key) != ed25519.PrivateKeySize || m == nil {
		return false
	}
	if m.RequestID != requestID || m.ProviderID != h.ProviderID {
		return false
	}
	if m.RouteSnapshotDigest == "" || m.CatalogID == "" || m.CatalogBodyDigest == "" || m.PromptHash == "" {
		return false
	}
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return false
	}
	keyID, err := ReceiptKeyID(pub)
	if err != nil || m.ProviderReceiptKeyID != keyID {
		return false
	}
	model := m.ModelID
	if m.ExecutionModelID != "" {
		if !strings.HasPrefix(m.ModelID, "pool/") {
			return false
		}
		model = m.ExecutionModelID
	}
	if !strings.EqualFold(model, h.ModelID) {
		return false
	}
	if h.ModelHash == "" || !strings.EqualFold(m.ExpectedCatalogModelHash, h.ModelHash) {
		return false
	}
	if a := m.PoolRuntimeAuthorization; a != nil {
		return a.PoolID != "" &&
			a.ManifestCoreDigest != "" &&
			a.RuntimeSource == h.RuntimeSource &&
			a.RequestID == m.RequestID &&
			a.AttemptN == m.AttemptN &&
			a.ProviderID == m.ProviderID &&
			a.RouteSnapshotDigest == m.RouteSnapshotDigest
	}
	return true
}

func signSettlementReceipt(key ed25519.PrivateKey, m *SettlementReceiptMetadata, modelHash string, res *llamaserver.ChatResult, terminalState string, terminalTSUnixMS int64) (string, error) {
	if modelHash == "" && m != nil {
		modelHash = m.ExpectedCatalogModelHash
	}
	modelHash = strings.ToLower(strings.TrimSpace(modelHash))
	if len(key) != ed25519.PrivateKeySize {
		return "", errors.New("receipt signing key is not configured")
	}
	if m == nil || res == nil {
		return "", errors.New("missing settlement metadata or inference result")
	}
	content := llamaserver.NormalizedContent(res.Content)
	deliveredBytes := int64(len([]byte(content)))
	if res.Usage.PromptTokens < 0 || res.Usage.CompletionTokens < 0 {
		return "", errors.New("inference result contains negative token usage")
	}
	zeroPrefixCancel := terminalState != "normal_done" && deliveredBytes == 0 && len(res.ToolCalls) == 0
	switch {
	case zeroPrefixCancel:
		// Empty-prefix buyer cancellation settles 0/0 billable tokens while carrying observed counts.
	case terminalState == "normal_done":
		if res.Usage.PromptTokens < 1 {
			return "", errors.New("inference result missing positive prompt token usage")
		}
	default:
		if res.Usage.PromptTokens < 1 || res.Usage.CompletionTokens < 1 {
			return "", errors.New("inference result missing positive token usage")
		}
	}
	var finish any
	if res.FinishReason != "" {
		finish = res.FinishReason
	}
	var toolCalls any
	if len(res.ToolCalls) > 0 {
		items := make([]any, 0, len(res.ToolCalls))
		for _, tc := range res.ToolCalls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			items = append(items, map[string]any{
				"id":   tc.ID,
				"type": typ,
				"function": map[string]any{
					"name":      tc.Name,
					"arguments": jcs.RawJSONString(tc.Arguments),
				},
			})
		}
		toolCalls = items
	}
	endByte := m.OutputPrefixStartByte + deliveredBytes
	outputValue := map[string]any{
		"content":                  content,
		"finish_reason":            finish,
		"output_prefix_end_byte":   endByte,
		"output_prefix_start_byte": m.OutputPrefixStartByte,
		"terminal_state":           terminalState,
		"tool_calls":               toolCalls,
	}
	outputHash, _, err := jcs.CanonicalSHA256Hex(outputValue)
	if err != nil {
		return "", fmt.Errorf("canonicalize settlement output: %w", err)
	}
	billableInput := res.Usage.PromptTokens
	billableOutput := res.Usage.CompletionTokens
	if zeroPrefixCancel {
		billableInput = 0
		billableOutput = 0
	}
	usageValue := map[string]any{
		"billable_input_tokens":  billableInput,
		"billable_output_tokens": billableOutput,
		"delivered_output_bytes": deliveredBytes,
		"observed_input_tokens":  res.Usage.PromptTokens,
		"observed_output_tokens": res.Usage.CompletionTokens,
	}
	tuple, err := jcs.CanonicalJSON(map[string]any{
		"account_scope":                 m.AccountScope,
		"attempt_n":                     m.AttemptN,
		"catalog_body_digest":           m.CatalogBodyDigest,
		"catalog_id":                    m.CatalogID,
		"expected_catalog_model_hash":   m.ExpectedCatalogModelHash,
		"issued_at_unix_ms":             terminalTSUnixMS,
		"model_hash":                    modelHash,
		"model_id":                      m.ModelID,
		"output_hash":                   outputHash,
		"output_prefix_end_byte":        endByte,
		"output_prefix_start_byte":      m.OutputPrefixStartByte,
		"prompt_hash":                   m.PromptHash,
		"provider_id":                   m.ProviderID,
		"provider_receipt_key_id":       m.ProviderReceiptKeyID,
		"receipt_version":               "4",
		"request_id":                    m.RequestID,
		"route_snapshot_digest":         m.RouteSnapshotDigest,
		"route_snapshot_mode":           m.RouteSnapshotMode,
		"route_snapshot_policy_version": m.RouteSnapshotPolicyVersion,
		"signature_key_alg":             "Ed25519",
		"terminal_state":                terminalState,
		"terminal_state_ts_unix_ms":     terminalTSUnixMS,
		"usage":                         usageValue,
	})
	if err != nil {
		return "", fmt.Errorf("canonicalize settlement receipt tuple: %w", err)
	}
	sig := ed25519.Sign(key, tuple)
	return base64.StdEncoding.EncodeToString(tuple) + "." + base64.StdEncoding.EncodeToString(sig), nil
}
