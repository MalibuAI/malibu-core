// Package ws implements the Malibu Coordinator provider WebSocket client,
// matching coordinator/internal/ws/messages.go frame schemas, v2 Ed25519
// authentication, Pillar B X25519+HKDF+A256GCM transport encryption, and v0.4
// settlement receipt signing.
package ws

import "encoding/json"

// HardwareSummary carries GPU/hardware telemetry in hello and heartbeat frames.
// Chip matches coordinator/internal/ws.HardwareSummary.Chip while the NVIDIA
// fields carry Season 1 Genesis Nodes telemetry.
type HardwareSummary struct {
	Chip           string `json:"chip,omitempty"`
	HardwareVendor string `json:"hardware_vendor,omitempty"`
	GPUModel       string `json:"gpu_model,omitempty"`
	VRAMGB         int    `json:"vram_gb,omitempty"`
	GPUCount       int    `json:"gpu_count,omitempty"`
	DriverVersion  string `json:"driver_version,omitempty"`
}

// Hello is the v1 provider handshake frame sent immediately after WS upgrade.
type Hello struct {
	Type                   string           `json:"type"`
	Version                int              `json:"version"`
	Tier                   int              `json:"tier"`
	ProviderID             string           `json:"provider_id"`
	Hostname               string           `json:"hostname"`
	ModelID                string           `json:"model_id"`
	ModelHash              string           `json:"model_hash,omitempty"`
	ModelHashAlgorithm     string           `json:"model_hash_algorithm,omitempty"`
	RuntimeSource          string           `json:"runtime_source,omitempty"`
	ModelParamsB           float64          `json:"model_params_b"`
	RAMGB                  int              `json:"ram_gb"`
	MaxContextTokens       int              `json:"max_context_tokens"`
	MaxConcurrency         int              `json:"max_concurrency"`
	ThroughputTPSEstimate  float64          `json:"throughput_tps_estimate"`
	BinaryVersion          string           `json:"binary_version"`
	CatalogReleaseID       string           `json:"catalog_release_id,omitempty"`
	CatalogPolicyVersion   string           `json:"catalog_policy_version,omitempty"`
	CandidateCatalogSHA256 string           `json:"catalog_candidate_sha256,omitempty"`
	CatalogSignerKeyID     string           `json:"catalog_signer_key_id,omitempty"`
	CandidateRowIdentity   string           `json:"catalog_row_identity,omitempty"`
	CompatibilitySetID     string           `json:"compatibility_set_id,omitempty"`
	ReferralCode           string           `json:"referral_code,omitempty"`
	HardwareSummary        *HardwareSummary `json:"hardware_summary,omitempty"`
}

// HelloAck is the coordinator's acceptance reply to Hello (and synthetic ack
// projected from v2 AuthResponse for ClientConfig.OnConnected).
type HelloAck struct {
	Type                   string `json:"type"`
	CoordinatorVersion     int    `json:"coordinator_version"`
	AssignedID             string `json:"assigned_id"`
	HeartbeatIntervalS     int    `json:"heartbeat_interval_s"`
	Tier                   string `json:"tier,omitempty"`
	AssignedProviderToken  string `json:"assigned_provider_token,omitempty"`
	AuthState              string `json:"auth_state,omitempty"`
	CatalogCompatible      bool   `json:"catalog_compatible,omitempty"`
	CatalogReleaseID       string `json:"catalog_release_id,omitempty"`
	CatalogPolicyVersion   string `json:"catalog_policy_version,omitempty"`
	CandidateCatalogSHA256 string `json:"catalog_candidate_sha256,omitempty"`
	CatalogSignerKeyID     string `json:"catalog_signer_key_id,omitempty"`
	EncryptedLegEnabled    bool   `json:"encrypted_leg_enabled,omitempty"`
}

// Tier2Caps advertises Pillar B and session frame capabilities during v2 auth.
type Tier2Caps struct {
	EncryptedLeg                   bool     `json:"encrypted_leg"`
	Attestation                    bool     `json:"attestation"`
	AEADSuites                     []string `json:"aead_suites"`
	ResponseChunkPlaintextEnvelope bool     `json:"response_chunk_plaintext_envelope,omitempty"`
	InBandAEADRekeyV1              bool     `json:"in_band_aead_rekey_v1,omitempty"`
	TrustedPoolV1                  bool     `json:"trusted_pool_v1,omitempty"`
	WSMaxMessageBytes              int64    `json:"ws_max_message_bytes,omitempty"`
}

// AuthChallenge is the coordinator's v2 challenge frame carrying its X25519 public key.
type AuthChallenge struct {
	Type                     string   `json:"type"`
	Version                  int      `json:"version"`
	AuthAttemptID            string   `json:"auth_attempt_id"`
	AssignedID               string   `json:"assigned_id"`
	AttestationChallenge     string   `json:"attestation_challenge"`
	AttestationFormats       []string `json:"attestation_formats"`
	CoordinatorECDHPublicKey string   `json:"coordinator_ecdh_public_key"`
	SelectedAEADSuite        string   `json:"selected_aead_suite"`
	SelectedAEAD             string   `json:"selected_aead,omitempty"`
	KeyID                    string   `json:"key_id,omitempty"`
	ExpiresAt                string   `json:"expires_at"`
}

// AuthResponseError describes a v2 auth rejection.
type AuthResponseError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// AuthEncryptedLegSession reports negotiated Pillar B parameters on auth_response.
type AuthEncryptedLegSession struct {
	Enabled                        bool   `json:"enabled"`
	Alg                            string `json:"alg"`
	KID                            string `json:"kid"`
	RekeyAfterRequests             int    `json:"rekey_after_requests"`
	RekeyAfterSeconds              int    `json:"rekey_after_seconds"`
	ResponseChunkPlaintextEnvelope bool   `json:"response_chunk_plaintext_envelope,omitempty"`
	InBandAEADRekeyV1              bool   `json:"in_band_aead_rekey_v1,omitempty"`
}

// AuthTier2Session wraps negotiated Tier-2 session controls in auth_response.
type AuthTier2Session struct {
	EncryptedLeg AuthEncryptedLegSession `json:"encrypted_leg"`
}

// AuthResponse is the coordinator's v2 acceptance or rejection reply.
type AuthResponse struct {
	Type                   string             `json:"type"`
	Version                int                `json:"version"`
	Status                 string             `json:"status"`
	AssignedID             string             `json:"assigned_id,omitempty"`
	HeartbeatIntervalS     int                `json:"heartbeat_interval_s,omitempty"`
	Tier                   string             `json:"tier,omitempty"`
	Tier2Session           *AuthTier2Session  `json:"tier2_session,omitempty"`
	Error                  *AuthResponseError `json:"error,omitempty"`
	AssignedProviderToken  string             `json:"assigned_provider_token,omitempty"`
	AuthState              string             `json:"auth_state,omitempty"`
	CatalogCompatible      bool               `json:"catalog_compatible,omitempty"`
	CatalogReleaseID       string             `json:"catalog_release_id,omitempty"`
	CatalogPolicyVersion   string             `json:"catalog_policy_version,omitempty"`
	CandidateCatalogSHA256 string             `json:"catalog_candidate_sha256,omitempty"`
	CatalogSignerKeyID     string             `json:"catalog_signer_key_id,omitempty"`
}

// AEADEnvelopeBody carries one Pillar B AES-256-GCM encrypted frame payload.
type AEADEnvelopeBody struct {
	Alg        string `json:"alg"`
	Seq        uint64 `json:"seq"`
	Nonce      string `json:"nonce"`
	AAD        string `json:"aad"`
	Ciphertext string `json:"ciphertext"`
	Tag        string `json:"tag"`
	KID        string `json:"kid"`
}

// AEADRekeyRequest initiates an in-band Pillar B key rotation.
type AEADRekeyRequest struct {
	Type                           string `json:"type"`
	Version                        int    `json:"version"`
	RekeyID                        string `json:"rekey_id"`
	AssignedID                     string `json:"assigned_id"`
	Reason                         string `json:"reason"`
	OldKID                         string `json:"old_kid"`
	CoordinatorECDHPublicKey       string `json:"coordinator_ecdh_public_key"`
	SelectedAEAD                   string `json:"selected_aead"`
	ExpiresAt                      string `json:"expires_at"`
	ResponseChunkPlaintextEnvelope bool   `json:"response_chunk_plaintext_envelope"`
}

// AEADRekeyResponse answers AEADRekeyRequest with a fresh X25519 public key.
type AEADRekeyResponse struct {
	Type                  string `json:"type"`
	Version               int    `json:"version"`
	RekeyID               string `json:"rekey_id"`
	AssignedID            string `json:"assigned_id"`
	OldKID                string `json:"old_kid"`
	NewKID                string `json:"new_kid"`
	ProviderECDHPublicKey string `json:"provider_ecdh_public_key"`
}

// AEADRekeyConfirmation carries encrypted commit / committed rekey proofs.
type AEADRekeyConfirmation struct {
	Type       string           `json:"type"`
	Version    int              `json:"version"`
	RekeyID    string           `json:"rekey_id"`
	AssignedID string           `json:"assigned_id"`
	OldKID     string           `json:"old_kid"`
	NewKID     string           `json:"new_kid"`
	Encrypted  bool             `json:"encrypted"`
	Enc        AEADEnvelopeBody `json:"enc"`
}

// AEADRekeyProof is the decrypted payload inside AEADRekeyConfirmation.
type AEADRekeyProof struct {
	Type                     string `json:"type"`
	Version                  int    `json:"version"`
	RekeyID                  string `json:"rekey_id"`
	ProviderID               string `json:"provider_id"`
	AssignedID               string `json:"assigned_id"`
	OldKID                   string `json:"old_kid"`
	NewKID                   string `json:"new_kid"`
	ProviderECDHPublicKey    string `json:"provider_ecdh_public_key"`
	CoordinatorECDHPublicKey string `json:"coordinator_ecdh_public_key"`
	SelectedAEAD             string `json:"selected_aead"`
	ExpiresAt                string `json:"expires_at"`
}

// MetricsSnapshot reports live slot counts in StateUpdate frames.
type MetricsSnapshot struct {
	SlotsFree  int `json:"slots_free"`
	SlotsTotal int `json:"slots_total"`
}

// StateUpdate transitions provider readiness on the coordinator.
type StateUpdate struct {
	Type            string          `json:"type"`
	State           string          `json:"state"`
	Reason          string          `json:"reason,omitempty"`
	MetricsSnapshot MetricsSnapshot `json:"metrics_snapshot"`
}

// Heartbeat reports liveness, capacity, recent throughput, model identity, and hardware telemetry.
type Heartbeat struct {
	Type                    string           `json:"type"`
	Status                  string           `json:"status"`
	ModelID                 string           `json:"model_id"`
	ModelHash               string           `json:"model_hash,omitempty"`
	ModelHashAlgorithm      string           `json:"model_hash_algorithm,omitempty"`
	ModelParamsB            float64          `json:"model_params_b"`
	RAMGB                   int              `json:"ram_gb"`
	MaxContextTokens        int              `json:"max_context_tokens"`
	MaxConcurrency          int              `json:"max_concurrency"`
	SlotsFree               int              `json:"slots_free"`
	SlotsTotal              int              `json:"slots_total"`
	ThroughputTPSEstimate   float64          `json:"throughput_tps_estimate"`
	RequestsServedSinceLast int              `json:"requests_served_since_last"`
	AvgLatencyMSSinceLast   float64          `json:"avg_latency_ms_since_last"`
	ThroughputTPSSinceLast  float64          `json:"throughput_tps_since_last"`
	HardwareSummary         *HardwareSummary `json:"hardware_summary,omitempty"`
}

// PoolRuntimeAuthorization is the coordinator's per-attempt authorization for
// Trusted Pool external-runtime requests.
type PoolRuntimeAuthorization struct {
	PoolID              string `json:"pool_id"`
	ManifestCoreDigest  string `json:"manifest_core_digest"`
	RuntimeSource       string `json:"runtime_source"`
	RequestID           string `json:"request_id"`
	AttemptN            int64  `json:"attempt_n"`
	ProviderID          string `json:"provider_id"`
	RouteSnapshotDigest string `json:"route_snapshot_digest"`
}

// SettlementReceiptMetadata carries the coordinator-bound settlement snapshot
// inputs required to sign a v0.4 receipt for this inference attempt.
type SettlementReceiptMetadata struct {
	AccountScope               string                    `json:"account_scope"`
	RequestID                  string                    `json:"request_id"`
	AttemptN                   int64                     `json:"attempt_n"`
	ProviderID                 string                    `json:"provider_id"`
	ProviderReceiptKeyID       string                    `json:"provider_receipt_key_id"`
	ModelID                    string                    `json:"model_id"`
	ExecutionModelID           string                    `json:"execution_model_id,omitempty"`
	ExpectedCatalogModelHash   string                    `json:"expected_catalog_model_hash"`
	CatalogID                  string                    `json:"catalog_id"`
	CatalogBodyDigest          string                    `json:"catalog_body_digest"`
	RouteSnapshotDigest        string                    `json:"route_snapshot_digest"`
	RouteSnapshotPolicyVersion string                    `json:"route_snapshot_policy_version"`
	RouteSnapshotMode          string                    `json:"route_snapshot_mode"`
	PromptHash                 string                    `json:"prompt_hash"`
	OutputPrefixStartByte      int64                     `json:"output_prefix_start_byte"`
	PendingDeadlineSeconds     int64                     `json:"pending_deadline_seconds"`
	PoolRuntimeAuthorization   *PoolRuntimeAuthorization `json:"pool_runtime_authorization,omitempty"`
}

// InferenceRequest is dispatched from the coordinator to the provider.
type InferenceRequest struct {
	Type            string                     `json:"type"`
	RequestID       string                     `json:"request_id"`
	Stream          bool                       `json:"stream"`
	ServedModelID   string                     `json:"served_model_id,omitempty"`
	Body            string                     `json:"body"`
	MaxOutputTokens *int                       `json:"max_output_tokens,omitempty"`
	BodyEncoding    string                     `json:"body_encoding,omitempty"`
	ConversationKey string                     `json:"conversation_key,omitempty"`
	Encrypted       bool                       `json:"encrypted,omitempty"`
	Enc             *AEADEnvelopeBody          `json:"enc,omitempty"`
	Settlement      *SettlementReceiptMetadata `json:"settlement,omitempty"`
}

// InferenceResponseChunk streams one SSE line (or the single non-streaming JSON body).
type InferenceResponseChunk struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Seq       int    `json:"seq"`
	Data      string `json:"data"`
}

// InferenceResponseEnd is the terminal frame for one inference request.
type InferenceResponseEnd struct {
	Type                          string          `json:"type"`
	RequestID                     string          `json:"request_id"`
	Status                        string          `json:"status"`
	ChunksSent                    int             `json:"chunks_sent"`
	Usage                         json.RawMessage `json:"usage,omitempty"`
	Error                         string          `json:"error,omitempty"`
	TerminalStateTSUnixMS         int64           `json:"terminal_state_ts_unix_ms,omitempty"`
	ReceiptPendingDeadlineSeconds int64           `json:"receipt_pending_deadline_seconds,omitempty"`
	LateReceiptSettlement         string          `json:"late_receipt_settlement,omitempty"`
	Receipt                       string          `json:"receipt,omitempty"`
}

// CancelRequest instructs the provider to abort an inflight inference request.
type CancelRequest struct {
	Type                 string `json:"type"`
	RequestID            string `json:"request_id"`
	Reason               string `json:"reason,omitempty"`
	DeliveredOutputBytes int64  `json:"delivered_output_bytes,omitempty"`
}

// PreflightRequest asks whether the provider can accept an upcoming request.
type PreflightRequest struct {
	Type            string `json:"type"`
	RequestID       string `json:"request_id"`
	EstimatedTokens int    `json:"estimated_tokens"`
}

// PreflightAck answers PreflightRequest.
type PreflightAck struct {
	Type             string `json:"type"`
	RequestID        string `json:"request_id"`
	Accepted         bool   `json:"accepted"`
	Reason           string `json:"reason,omitempty"`
	MaxContextTokens int    `json:"max_context_tokens"`
}

// DrainStatus reports graceful drain progress to the coordinator.
type DrainStatus struct {
	Type             string `json:"type"`
	Phase            string `json:"phase"`
	InflightRequests int    `json:"inflight_requests"`
}
