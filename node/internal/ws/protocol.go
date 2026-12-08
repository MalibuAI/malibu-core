// Package ws implements the Malibu Coordinator provider WebSocket client,
// matching coordinator/internal/ws/messages.go frame schemas and exponential
// backoff reconnection semantics.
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
	Type                  string           `json:"type"`
	Version               int              `json:"version"`
	Tier                  int              `json:"tier"`
	ProviderID            string           `json:"provider_id"`
	Hostname              string           `json:"hostname"`
	ModelID               string           `json:"model_id"`
	ModelHash             string           `json:"model_hash,omitempty"`
	ModelHashAlgorithm    string           `json:"model_hash_algorithm,omitempty"`
	RuntimeSource         string           `json:"runtime_source,omitempty"`
	ModelParamsB          float64          `json:"model_params_b"`
	RAMGB                 int              `json:"ram_gb"`
	MaxContextTokens      int              `json:"max_context_tokens"`
	MaxConcurrency        int              `json:"max_concurrency"`
	ThroughputTPSEstimate float64          `json:"throughput_tps_estimate"`
	BinaryVersion         string           `json:"binary_version"`
	CompatibilitySetID    string           `json:"compatibility_set_id,omitempty"`
	ReferralCode          string           `json:"referral_code,omitempty"`
	HardwareSummary       *HardwareSummary `json:"hardware_summary,omitempty"`
}

// HelloAck is the coordinator's acceptance reply to Hello.
type HelloAck struct {
	Type                  string `json:"type"`
	CoordinatorVersion    int    `json:"coordinator_version"`
	AssignedID            string `json:"assigned_id"`
	HeartbeatIntervalS    int    `json:"heartbeat_interval_s"`
	Tier                  string `json:"tier,omitempty"`
	AssignedProviderToken string `json:"assigned_provider_token,omitempty"`
	AuthState             string `json:"auth_state,omitempty"`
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

// Heartbeat reports liveness, capacity, recent throughput, and hardware telemetry.
type Heartbeat struct {
	Type                    string           `json:"type"`
	Status                  string           `json:"status"`
	ModelID                 string           `json:"model_id"`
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

// InferenceRequest is dispatched from the coordinator to the provider.
type InferenceRequest struct {
	Type            string `json:"type"`
	RequestID       string `json:"request_id"`
	Stream          bool   `json:"stream"`
	ServedModelID   string `json:"served_model_id,omitempty"`
	Body            string `json:"body"`
	MaxOutputTokens *int   `json:"max_output_tokens,omitempty"`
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
	Type                  string          `json:"type"`
	RequestID             string          `json:"request_id"`
	Status                string          `json:"status"`
	ChunksSent            int             `json:"chunks_sent"`
	Usage                 json.RawMessage `json:"usage,omitempty"`
	Error                 string          `json:"error,omitempty"`
	TerminalStateTSUnixMS int64           `json:"terminal_state_ts_unix_ms,omitempty"`
}

// CancelRequest instructs the provider to abort an inflight inference request.
type CancelRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Reason    string `json:"reason,omitempty"`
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
