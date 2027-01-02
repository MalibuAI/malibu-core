package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

type Config struct {
	Listen        ListenConfig        `yaml:"listen"`
	Proxy         ProxyConfig         `yaml:"proxy"`
	Public        PublicConfig        `yaml:"public"`
	Coordinator   CoordinatorConfig   `yaml:"coordinator"`
	Storage       StorageConfig       `yaml:"storage"`
	Auth          AuthConfig          `yaml:"auth"`
	Quotas        QuotasConfig        `yaml:"quotas"`
	Limits        LimitsConfig        `yaml:"limits"`
	KillSwitch    KillSwitchConfig    `yaml:"kill_switch"`
	Capacity      CapacityConfig      `yaml:"capacity"`
	Timeouts      TimeoutsConfig      `yaml:"timeouts"`
	Settlement    SettlementConfig    `yaml:"settlement"`
	CORS          CORSConfig          `yaml:"cors"`
	Routing       RoutingConfig       `yaml:"routing"`
	Retry503      Retry503Config      `yaml:"retry_503"`
	Explorer      ExplorerConfig      `yaml:"explorer"`
	Features      FeaturesConfig      `yaml:"features"`
	RouterBackend RouterBackendConfig `yaml:"router_backend"`
	RuntimePolicy RuntimePolicyConfig `yaml:"runtime_policy"`
	Notifications NotificationsConfig `yaml:"notifications"`
	Support       SupportConfig       `yaml:"support"`
	// Admin holds the inbound operator keys, one per scope (admin.go).
	Admin AdminConfig `yaml:"admin"`
	// SellerMarketplace is the SPEC-056 seller marketplace (off by default).
	SellerMarketplace SellerMarketplaceConfig `yaml:"seller_marketplace"`
}

type RouterBackendConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled,omitempty"`
	BaseURL string `yaml:"base_url" json:"base_url,omitempty"`
	APIKey  string `yaml:"api_key" json:"-"`
	// RelayBaseURL optionally pins the measured Relay origin (scheme://host)
	// used to hydrate dynamic relay_routes from signed runtime policy.
	RelayBaseURL string `yaml:"relay_base_url,omitempty" json:"relay_base_url,omitempty"`
	// RelayAPIKey optionally supplies the Relay bearer key for dynamic
	// relay_routes (supports env:VAR). When empty, gateway checks
	// MALIBU_RELAY_API_KEY or unique static /_relay/* leg credentials.
	RelayAPIKey              string                       `yaml:"relay_api_key,omitempty" json:"-"`
	TimeoutSeconds           int                          `yaml:"timeout_s" json:"timeout_s,omitempty"`
	HeaderTimeoutSeconds     int                          `yaml:"header_timeout_s,omitempty" json:"header_timeout_s,omitempty"`
	MaxConcurrency           int                          `yaml:"max_concurrency" json:"max_concurrency,omitempty"`
	PerModelConcurrency      int                          `yaml:"per_model_concurrency" json:"per_model_concurrency,omitempty"`
	CacheKeySecret           string                       `yaml:"cache_key_secret" json:"-"`
	BreakerFailureThreshold  int                          `yaml:"breaker_failure_threshold" json:"breaker_failure_threshold,omitempty"`
	BreakerCooldownSeconds   int                          `yaml:"breaker_cooldown_s" json:"breaker_cooldown_s,omitempty"`
	RateLimitCooldownSeconds int                          `yaml:"rate_limit_cooldown_s,omitempty" json:"rate_limit_cooldown_s,omitempty"`
	AdaptiveScoring          *bool                        `yaml:"adaptive_scoring,omitempty" json:"adaptive_scoring,omitempty"`
	AdaptiveHysteresisMargin float64                      `yaml:"adaptive_hysteresis_margin,omitempty" json:"adaptive_hysteresis_margin,omitempty"`
	PreTokenBufferChunks     int                          `yaml:"pre_token_buffer_chunks,omitempty" json:"pre_token_buffer_chunks,omitempty"`
	PreTokenBufferBytes      int                          `yaml:"pre_token_buffer_bytes,omitempty" json:"pre_token_buffer_bytes,omitempty"`
	TTFTMinCutoffMs          int                          `yaml:"ttft_min_cutoff_ms,omitempty" json:"ttft_min_cutoff_ms,omitempty"`
	TTFTMaxCutoffMs          int                          `yaml:"ttft_max_cutoff_ms,omitempty" json:"ttft_max_cutoff_ms,omitempty"`
	HedgedRacingDelayMs      int                          `yaml:"hedged_racing_delay_ms,omitempty" json:"hedged_racing_delay_ms,omitempty"`
	StrictEquivalenceGating  *bool                        `yaml:"strict_equivalence_gating,omitempty" json:"strict_equivalence_gating,omitempty"`
	FlopProofEnabled         bool                         `yaml:"flop_proof_enabled,omitempty" json:"flop_proof_enabled,omitempty"`
	CoordinatorFlopSubmitURL string                       `yaml:"coordinator_flop_submit_url,omitempty" json:"coordinator_flop_submit_url,omitempty"`
	SnapshotPath             string                       `yaml:"snapshot_path,omitempty" json:"snapshot_path,omitempty"`
	SnapshotSigPath          string                       `yaml:"snapshot_sig_path,omitempty" json:"snapshot_sig_path,omitempty"`
	SnapshotPublicKeys       map[string]string            `yaml:"snapshot_public_keys,omitempty" json:"-"`
	SnapshotPollSeconds      int                          `yaml:"snapshot_poll_s,omitempty" json:"snapshot_poll_s,omitempty"`
	Discovery                RouterBackendDiscoveryConfig `yaml:"discovery,omitempty" json:"discovery,omitempty"`
	Models                   []RouterBackendModelConfig   `yaml:"models" json:"models"`

	// UnlimitedPaceMaxWaitSeconds bounds how long the gateway holds one
	// Unlimited slow-lane request before answering 429 (0 = default 210 s).
	// At most MaxUnlimitedPaceMaxWaitSeconds: agent clients count the wait
	// for response headers against a 5 minute idle timeout.
	UnlimitedPaceMaxWaitSeconds int `yaml:"unlimited_pace_max_wait_s,omitempty" json:"unlimited_pace_max_wait_s,omitempty"`
	// PassReplicaCount divides per-replica Pass RPM limits across gateway
	// replicas (0 or 1 = single replica).
	PassReplicaCount int `yaml:"pass_replica_count,omitempty" json:"pass_replica_count,omitempty"`
	// PassAbuseScoring enables gateway-side hashed subnet/ASN/UA telemetry and
	// periodic escalation scoring for Malibu Pass (disabled by default).
	PassAbuseScoring PassAbuseScoringConfig `yaml:"pass_abuse_scoring,omitempty" json:"pass_abuse_scoring,omitempty"`
	// UnlimitedMaxInflight caps the Unlimited Plan requests in flight per
	// gateway instance across all accounts (0 = no cap, the default), so subscribers
	// cannot fill the shared global/model slots paid traffic also needs. A
	// request over the cap is closed at zero and answered 503
	// unlimited_capacity_unavailable (Retry-After: 5) at once, without waiting.
	// The cap is first come, first served across accounts (no per-account
	// share), so size it well above one large account's 25 slots.
	UnlimitedMaxInflight int `yaml:"unlimited_max_inflight,omitempty" json:"unlimited_max_inflight,omitempty"`
	// ImageModels are routed image-generation models (SPEC-006 §5.12).
	ImageModels []RouterBackendImageModelConfig `yaml:"image_models,omitempty" json:"image_models,omitempty"`
	// ImageMaxConcurrency caps image jobs in flight per gateway instance,
	// separately from chat streams (default 4; each job may hold tens of MiB).
	ImageMaxConcurrency int `yaml:"image_max_concurrency,omitempty" json:"image_max_concurrency,omitempty"`
	// VideoModels are routed asynchronous video models (SPEC-006-R033).
	VideoModels []RouterBackendVideoModelConfig `yaml:"video_models,omitempty" json:"video_models,omitempty"`
	// AudioModels are routed voice models (SPEC-006-R041).
	AudioModels []RouterBackendAudioModelConfig `yaml:"audio_models,omitempty" json:"audio_models,omitempty"`
	// AudioMaxConcurrency caps speech and transcription jobs in flight per
	// gateway instance (default 8); RealtimeMaxSessions caps open realtime
	// sessions (default 32).
	AudioMaxConcurrency int `yaml:"audio_max_concurrency,omitempty" json:"audio_max_concurrency,omitempty"`
	RealtimeMaxSessions int `yaml:"realtime_max_sessions,omitempty" json:"realtime_max_sessions,omitempty"`
	// VideoMaxActivePerAccount and VideoMaxActive cap video jobs that are
	// not yet terminal (defaults 2 and 32).
	VideoMaxActivePerAccount int `yaml:"video_max_active_per_account,omitempty" json:"video_max_active_per_account,omitempty"`
	VideoMaxActive           int `yaml:"video_max_active,omitempty" json:"video_max_active,omitempty"`
	// VideoMaxCreatesPerHour caps video jobs one account may create per
	// hour (default 30).
	VideoMaxCreatesPerHour int `yaml:"video_max_creates_per_hour,omitempty" json:"video_max_creates_per_hour,omitempty"`
	// VideoInputReferenceMaxTotalBytes caps the memory all held start
	// frames may use together (default 64 MiB, at most 128 MiB).
	VideoInputReferenceMaxTotalBytes int64 `yaml:"video_input_reference_max_total_bytes,omitempty" json:"video_input_reference_max_total_bytes,omitempty"`
	// VideoInputReferenceMaxDimension caps a start frame's width and height
	// in pixels (default 4096, at most 8192), read from the image header on
	// upload.
	VideoInputReferenceMaxDimension int `yaml:"video_input_reference_max_dimension,omitempty" json:"video_input_reference_max_dimension,omitempty"`
	// VideoInputMaxBytes caps one input video clip for video-to-video
	// (default and maximum 50 MiB, at least 1 MiB).
	VideoInputMaxBytes int64 `yaml:"video_input_max_bytes,omitempty" json:"video_input_max_bytes,omitempty"`
	// VideoInputMaxTotalBytes caps the memory all held input video clips
	// may use together, separately from the start-frame budget (default
	// 192 MiB, at most 512 MiB, at least one clip).
	VideoInputMaxTotalBytes int64 `yaml:"video_input_max_total_bytes,omitempty" json:"video_input_max_total_bytes,omitempty"`
	// VideoRelayBaseURLs lists the upstream video bases that are Malibu
	// relay facades. A video model whose effective base_url, normalized
	// with NormalizeVideoBaseURL, equals one of them exactly is a relay
	// target and gets the per-account buyer reference on video creates.
	// Unset: the comma-separated MALIBU_RELAY_BASE_URLS environment value.
	VideoRelayBaseURLs []string `yaml:"video_relay_base_urls,omitempty" json:"-"`
	// VideoBuyerRefSecret keys the buyer reference (HMAC-SHA256, at least
	// 32 bytes; env:VAR supported). It is never logged or sent anywhere.
	// Unset: the MALIBU_RELAY_BUYER_REF_SECRET environment value.
	VideoBuyerRefSecret string `yaml:"video_buyer_ref_secret,omitempty" json:"-"`
	// SlotQueueMaxWaitMs ([0, 30000]) and SlotQueueMaxDepth ([0, 512]) bound
	// the FIFO wait for a routed concurrency slot (SPEC-006-R030 item 5).
	// Both 0 (default) refuses at once with 429 routed_backend_busy; both
	// must be set together.
	SlotQueueMaxWaitMs int `yaml:"slot_queue_max_wait_ms,omitempty" json:"slot_queue_max_wait_ms,omitempty"`
	SlotQueueMaxDepth  int `yaml:"slot_queue_max_depth,omitempty" json:"slot_queue_max_depth,omitempty"`
	// RelayRequestGzip sends large plaintext request bodies gzip-compressed
	// to Malibu relay targets (/_relay/ base URLs), never to other upstreams
	// and never for sealed (EHBP) requests. Off by default: turn it on only
	// when every configured relay decodes Content-Encoding: gzip, because a
	// refused body is not sent again uncompressed.
	RelayRequestGzip bool `yaml:"relay_request_gzip,omitempty" json:"relay_request_gzip,omitempty"`
	// OfflineAdmit is the routed offline admit (SPEC-006-R030 item 3): admit
	// a funded routed request locally while the coordinator admit is
	// unreachable, journal it and replay it later. Off by default; the
	// coordinator must run with routed_billing.late_admit.enabled first.
	OfflineAdmit RouterBackendOfflineAdmitConfig `yaml:"offline_admit,omitempty" json:"offline_admit,omitempty"`
	// FreeAccess is the free routed model perk: see RouterBackendFreeAccessConfig.
	FreeAccess RouterBackendFreeAccessConfig `yaml:"free_access,omitempty" json:"free_access,omitempty"`
	// DefaultOmittedMaxOutputTokens is the output cap applied to a plaintext
	// routed request that omits max_tokens / max_completion_tokens /
	// max_output_tokens for a model with a configured max_output_tokens
	// (EHBP keeps its ceiling: the sealed body may name its own limit). The request gets min(this, the model's
	// output ceiling), sent upstream and used as the billing hold bound.
	// /v1/models still advertises the full ceiling, and an explicit client
	// value up to the ceiling is unchanged. 0 = default 16384; at most
	// ModelMaxOutputTokensCeiling (set it to that to keep the full ceiling).
	DefaultOmittedMaxOutputTokens int64 `yaml:"default_omitted_max_output_tokens,omitempty" json:"default_omitted_max_output_tokens,omitempty"`
	// AutoRoutingEnabled enables Layer 2 cross-model auto-routing selectors
	// and virtual presets backed by Relay /_relay/auto/v1/*. Off by default.
	AutoRoutingEnabled bool `yaml:"auto_routing_enabled,omitempty" json:"auto_routing_enabled,omitempty"`
	// AutoRoutingTimeoutMs bounds the Relay /_relay/auto/v1/resolve call
	// (0 = default 1500 ms; max 10000 ms).
	AutoRoutingTimeoutMs int `yaml:"auto_routing_timeout_ms,omitempty" json:"auto_routing_timeout_ms,omitempty"`
}

// DefaultRoutedOmittedMaxOutputTokens is the default for
// router_backend.default_omitted_max_output_tokens.
const DefaultRoutedOmittedMaxOutputTokens int64 = 16384

// EffectiveDefaultOmittedMaxOutputTokens returns the configured omitted
// max-tokens default, or DefaultRoutedOmittedMaxOutputTokens when unset.
func (rb RouterBackendConfig) EffectiveDefaultOmittedMaxOutputTokens() int64 {
	if rb.DefaultOmittedMaxOutputTokens > 0 {
		return rb.DefaultOmittedMaxOutputTokens
	}
	return DefaultRoutedOmittedMaxOutputTokens
}

// RouterBackendFreeAccessModelConfig configures one free model in multi-model
// free access mode.
type RouterBackendFreeAccessModelConfig struct {
	// ModelID is the public free model id (bare lowercase slug ending in "-free").
	ModelID string `yaml:"model_id" json:"model_id"`
	// PaidModelID is the routed paid model the free one shadows and that 429s
	// point to. Must not end in "-free".
	PaidModelID string `yaml:"paid_model_id" json:"paid_model_id"`
	// UpstreamID is the relay's free service slug.
	UpstreamID string `yaml:"upstream_id" json:"upstream_id"`
	// MinTier is the minimum tier advertised in /v1/models (test_drive,
	// entry_paid, or pro_plus; defaults to entry_paid).
	MinTier string `yaml:"min_tier,omitempty" json:"min_tier,omitempty"`
	// MaxOutputTokens optionally caps output tokens on this free model (clamped
	// to the paid model's ceiling when positive).
	MaxOutputTokens int64 `yaml:"max_output_tokens,omitempty" json:"max_output_tokens,omitempty"`
	// ContextWindow optionally caps context tokens on this free model (clamped
	// to the paid model's ceiling when positive).
	ContextWindow int64 `yaml:"context_window,omitempty" json:"context_window,omitempty"`
	// StartsAt and ExpiresAt optionally announce a scheduled rotation window
	// as RFC 3339 timestamps (normalized to UTC). They are advertised under
	// free_access in /v1/models so clients can switch to PaidModelID ahead of
	// a rotation; empty means open-ended. Informational only: routing and
	// admission are unchanged.
	StartsAt  string `yaml:"starts_at,omitempty" json:"starts_at,omitempty"`
	ExpiresAt string `yaml:"expires_at,omitempty" json:"expires_at,omitempty"`
}

// RouterBackendFreeAccessConfig serves one or more ModelIDs at no charge to
// entitled accounts. The coordinator decides entitlement and daily limits
// (free_access.*) and admits a zero-bound hold; the gateway sends each
// request only to the relay leg of its PaidModelID, re-pointed at the relay's
// free service UpstreamID, with an opaque per-account reference. There is no
// fallback: when the free service is off, busy, gone or over its limit the
// gateway answers 429 naming PaidModelID.
//
// Every configured ModelID, and every "-free" spelling that resolves to a
// known paid model in router_backend, is claimed by this feature, so a free
// or expired "-free" request is never routed or billed as a paid model even
// while Enabled is false.
type RouterBackendFreeAccessConfig struct {
	// Enabled serves the free model(s) and lists them in /v1/models. Default false.
	Enabled bool `yaml:"enabled" json:"enabled,omitempty"`
	// ModelID is the legacy public free model id (default
	// deepseek-v4.1-flash-1214-free). Used when Models is empty.
	ModelID string `yaml:"model_id,omitempty" json:"model_id,omitempty"`
	// PaidModelID is the legacy routed paid model the free one shadows and
	// that 429s point to (default deepseek-v4.1-flash-1214). Used when Models is empty.
	PaidModelID string `yaml:"paid_model_id,omitempty" json:"paid_model_id,omitempty"`
	// UpstreamID is the legacy relay's free service slug (default
	// deepseek-v4.1-flash-1214-free). Used when Models is empty.
	UpstreamID string `yaml:"upstream_id,omitempty" json:"upstream_id,omitempty"`
	// Models configures multi-model free access. When non-empty, it supersedes
	// the legacy single-model fields above.
	Models []RouterBackendFreeAccessModelConfig `yaml:"models,omitempty" json:"models,omitempty"`
}

// Free access defaults and tier names.
const (
	DefaultFreeAccessModelID     = "deepseek-v4.1-flash-1214-free"
	DefaultFreeAccessPaidModelID = "deepseek-v4.1-flash-1214"
	DefaultFreeAccessUpstreamID  = "deepseek-v4.1-flash-1214-free"

	FreeAccessTierTestDrive = "test_drive"
	FreeAccessTierEntryPaid = "entry_paid"
	FreeAccessTierProPlus   = "pro_plus"

	// FreeAccessMaxContextWindowCeiling bounds per-model free_access context_window overrides.
	FreeAccessMaxContextWindowCeiling int64 = 2_000_000
)

// Effective returns the legacy single-model config with defaults filled in for
// empty ids.
func (f RouterBackendFreeAccessConfig) Effective() RouterBackendFreeAccessConfig {
	f.ModelID = strings.ToLower(strings.TrimSpace(f.ModelID))
	if f.ModelID == "" {
		f.ModelID = DefaultFreeAccessModelID
	}
	f.PaidModelID = strings.TrimSpace(f.PaidModelID)
	if f.PaidModelID == "" {
		f.PaidModelID = DefaultFreeAccessPaidModelID
	}
	f.UpstreamID = strings.TrimSpace(f.UpstreamID)
	if f.UpstreamID == "" {
		f.UpstreamID = DefaultFreeAccessUpstreamID
	}
	return f
}

// EffectiveModels returns the normalized list of free access models. When
// Models is non-empty, it is returned normalized; otherwise the legacy
// single-model fields are mapped to a 1-element slice with min_tier entry_paid.
func (f RouterBackendFreeAccessConfig) EffectiveModels() []RouterBackendFreeAccessModelConfig {
	if len(f.Models) > 0 {
		out := make([]RouterBackendFreeAccessModelConfig, 0, len(f.Models))
		for _, m := range f.Models {
			minTier := strings.ToLower(strings.TrimSpace(m.MinTier))
			if minTier == "" {
				minTier = FreeAccessTierEntryPaid
			}
			out = append(out, RouterBackendFreeAccessModelConfig{
				ModelID:         strings.ToLower(strings.TrimSpace(m.ModelID)),
				PaidModelID:     strings.TrimSpace(m.PaidModelID),
				UpstreamID:      strings.TrimSpace(m.UpstreamID),
				MinTier:         minTier,
				MaxOutputTokens: m.MaxOutputTokens,
				ContextWindow:   m.ContextWindow,
				StartsAt:        normalizeFreeAccessTimestamp(m.StartsAt),
				ExpiresAt:       normalizeFreeAccessTimestamp(m.ExpiresAt),
			})
		}
		return out
	}
	e := f.Effective()
	return []RouterBackendFreeAccessModelConfig{{
		ModelID:     e.ModelID,
		PaidModelID: e.PaidModelID,
		UpstreamID:  e.UpstreamID,
		MinTier:     FreeAccessTierEntryPaid,
	}}
}

// parseFreeAccessTimestamp parses an optional RFC 3339 free_access window
// timestamp; empty (after trimming) yields the zero time.
func parseFreeAccessTimestamp(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// normalizeFreeAccessTimestamp renders a valid timestamp as RFC 3339 UTC
// (second precision) and anything empty or unparsable as "".
func normalizeFreeAccessTimestamp(v string) string {
	t, err := parseFreeAccessTimestamp(v)
	if err != nil || t.IsZero() {
		return ""
	}
	return t.Truncate(time.Second).Format(time.RFC3339)
}

func validateFreeAccessToken(name, v string) error {
	if len(v) > 128 {
		return fmt.Errorf("%s must be at most 128 characters", name)
	}
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' || ch == '_' || ch == '/') {
			return fmt.Errorf("%s contains invalid character %q", name, ch)
		}
	}
	return nil
}

func validateFreeAccessTier(name, tier string) error {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "", FreeAccessTierTestDrive, FreeAccessTierEntryPaid, FreeAccessTierProPlus:
		return nil
	default:
		return fmt.Errorf("%s must be one of %q, %q, %q", name, FreeAccessTierTestDrive, FreeAccessTierEntryPaid, FreeAccessTierProPlus)
	}
}

func validateRouterBackendFreeAccess(f RouterBackendFreeAccessConfig) error {
	if len(f.Models) > 0 {
		seen := make(map[string]struct{}, len(f.Models))
		for i, raw := range f.Models {
			prefix := fmt.Sprintf("router_backend.free_access.models[%d]", i)
			modelID := strings.TrimSpace(raw.ModelID)
			paidID := strings.TrimSpace(raw.PaidModelID)
			upstreamID := strings.TrimSpace(raw.UpstreamID)
			if modelID == "" {
				return fmt.Errorf("%s.model_id is required", prefix)
			}
			if paidID == "" {
				return fmt.Errorf("%s.paid_model_id is required", prefix)
			}
			if upstreamID == "" {
				return fmt.Errorf("%s.upstream_id is required", prefix)
			}
			for _, item := range []struct{ name, v string }{
				{prefix + ".model_id", modelID},
				{prefix + ".paid_model_id", paidID},
				{prefix + ".upstream_id", upstreamID},
			} {
				if err := validateFreeAccessToken(item.name, item.v); err != nil {
					return err
				}
			}
			if modelID != strings.ToLower(modelID) || !strings.HasSuffix(modelID, "-free") || strings.TrimSuffix(modelID, "-free") == "" || strings.Contains(modelID, "/") {
				return fmt.Errorf("%s.model_id must be a bare lowercase model id ending in -free", prefix)
			}
			if strings.HasPrefix(StripMalibuModelPrefix(paidID), "pool/") {
				return fmt.Errorf("%s.paid_model_id must not use pool/ namespace", prefix)
			}
			if strings.HasSuffix(strings.ToLower(paidID), "-free") {
				return fmt.Errorf("%s.paid_model_id must not end in -free", prefix)
			}
			if err := validateFreeAccessTier(prefix+".min_tier", raw.MinTier); err != nil {
				return err
			}
			if raw.MaxOutputTokens < 0 || raw.MaxOutputTokens > ModelMaxOutputTokensCeiling {
				return fmt.Errorf("%s.max_output_tokens must be in [0, %d]", prefix, ModelMaxOutputTokensCeiling)
			}
			if raw.ContextWindow < 0 || raw.ContextWindow > FreeAccessMaxContextWindowCeiling {
				return fmt.Errorf("%s.context_window must be in [0, %d]", prefix, FreeAccessMaxContextWindowCeiling)
			}
			startsAt, err := parseFreeAccessTimestamp(raw.StartsAt)
			if err != nil {
				return fmt.Errorf("%s.starts_at must be an RFC 3339 timestamp: %w", prefix, err)
			}
			expiresAt, err := parseFreeAccessTimestamp(raw.ExpiresAt)
			if err != nil {
				return fmt.Errorf("%s.expires_at must be an RFC 3339 timestamp: %w", prefix, err)
			}
			if !startsAt.IsZero() && !expiresAt.IsZero() && !startsAt.Truncate(time.Second).Before(expiresAt.Truncate(time.Second)) {
				return fmt.Errorf("%s.starts_at must be before expires_at", prefix)
			}
			if _, dup := seen[modelID]; dup {
				return fmt.Errorf("%s.model_id duplicates %q", prefix, modelID)
			}
			seen[modelID] = struct{}{}
		}
		return nil
	}
	e := f.Effective()
	for _, item := range []struct{ name, v string }{
		{"router_backend.free_access.model_id", e.ModelID},
		{"router_backend.free_access.paid_model_id", e.PaidModelID},
		{"router_backend.free_access.upstream_id", e.UpstreamID},
	} {
		if err := validateFreeAccessToken(item.name, item.v); err != nil {
			return err
		}
	}
	if !strings.HasSuffix(e.ModelID, "-free") || strings.TrimSuffix(e.ModelID, "-free") == "" || strings.Contains(e.ModelID, "/") {
		return fmt.Errorf("router_backend.free_access.model_id must be a bare model id ending in -free")
	}
	if strings.HasPrefix(StripMalibuModelPrefix(e.PaidModelID), "pool/") {
		return fmt.Errorf("router_backend.free_access.paid_model_id must not use pool/ namespace")
	}
	if strings.HasSuffix(strings.ToLower(e.PaidModelID), "-free") {
		return fmt.Errorf("router_backend.free_access.paid_model_id must not end in -free")
	}
	return nil
}

// RouterBackendOfflineAdmitConfig bounds the routed offline admit. The cap is
// per gateway process: each blue/green colour keeps its own.
type RouterBackendOfflineAdmitConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled,omitempty"`
	// MaxCreditsPerAccount is the absolute per-account cap on unreconciled
	// offline exposure (micro-USD credits; default 1_000_000 = $1).
	MaxCreditsPerAccount int64 `yaml:"max_credits_per_account" json:"max_credits_per_account,omitempty"`
	// BalancePercent caps exposure at this share of the last known prepaid
	// balance (default 10).
	BalancePercent int64 `yaml:"balance_percent" json:"balance_percent,omitempty"`
	// SnapshotMaxAgeSeconds is how old the last admit snapshot of an account
	// may be for an offline admit (default 900).
	SnapshotMaxAgeSeconds int `yaml:"snapshot_max_age_seconds" json:"snapshot_max_age_seconds,omitempty"`
	// MaxOpenHoldsPerAccount caps an account's offline holds not yet sealed
	// (default 500: a busy agent through a 3-minute outage; the money at
	// risk is bounded by MaxCreditsPerAccount and BalancePercent).
	MaxOpenHoldsPerAccount int `yaml:"max_open_holds_per_account" json:"max_open_holds_per_account,omitempty"`
	// MaxOpenHoldsTotal caps this process's offline holds not yet sealed
	// (default 50000: a 3-minute outage at 250 requests/s with margin).
	MaxOpenHoldsTotal int `yaml:"max_open_holds_total" json:"max_open_holds_total,omitempty"`
	// MaxPromptTokensBound refuses an offline admit whose prompt bound is
	// at or above it (default 128000) when the snapshot carries no
	// long-context prefill tiers (a coordinator before offline admit v2):
	// set it at or below the smallest tier's min_prompt_tokens so an
	// offline bound is never priced below the coordinator's. A v2 snapshot
	// reports the tiers and the gateway prices long prompts with them.
	MaxPromptTokensBound int64 `yaml:"max_prompt_tokens_bound" json:"max_prompt_tokens_bound,omitempty"`
	// Replay per recovery pass: at most RecoveryBatchLimit records (default
	// 2000), RecoveryConcurrency at once (4), RecoveryMaxPerSecond late
	// admits a second (50). A pass stops when the coordinator is
	// unavailable and halves its rate when it is slow.
	RecoveryBatchLimit   int `yaml:"recovery_batch_limit" json:"recovery_batch_limit,omitempty"`
	RecoveryConcurrency  int `yaml:"recovery_concurrency" json:"recovery_concurrency,omitempty"`
	RecoveryMaxPerSecond int `yaml:"recovery_max_per_second" json:"recovery_max_per_second,omitempty"`
}

type RouterBackendDiscoveryConfig struct {
	Enabled                bool                                 `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	PollSeconds            int                                  `yaml:"poll_s,omitempty" json:"poll_s,omitempty"`
	TimeoutSeconds         int                                  `yaml:"timeout_s,omitempty" json:"timeout_s,omitempty"`
	Allowlist              []string                             `yaml:"allowlist,omitempty" json:"allowlist,omitempty"`
	Blocklist              []string                             `yaml:"blocklist,omitempty" json:"blocklist,omitempty"`
	RequireRateCardRow     bool                                 `yaml:"require_rate_card_row,omitempty" json:"require_rate_card_row,omitempty"`
	EnrichStaticModels     *bool                                `yaml:"enrich_static_models,omitempty" json:"enrich_static_models,omitempty"`
	DefaultMaxOutputTokens int64                                `yaml:"default_max_output_tokens,omitempty" json:"default_max_output_tokens,omitempty"`
	DefaultContextWindow   int                                  `yaml:"default_context_window,omitempty" json:"default_context_window,omitempty"`
	Sources                []RouterBackendDiscoverySourceConfig `yaml:"sources,omitempty" json:"sources,omitempty"`
	// HideCatalogDuplicates (default true) keeps a discovered relay model off
	// /v1/models and out of routing (a request for it gets 404) when it is an
	// alias spelling of a static or snapshot model: the same name as that
	// model's id or an alias after dropping any org prefix and ignoring case
	// and punctuation (z-ai/glm-5.3 for glm-5.3, qwen-3-8-27b for
	// qwen3.8-27b), or the upstream_id of one of its plaintext legs on a
	// discovery source. Ids with characters outside [A-Za-z0-9._:/-] are never
	// hidden. keep_catalog_duplicates (same exact / "prefix*" patterns as
	// allowlist, but it never restricts discovery) keeps matching ids listed.
	// Hidden ids are logged when the set changes. Relay-only models
	// with no configured twin are unaffected; bound those with allowlist /
	// blocklist. Set false to restore the previous merge. Older gateway
	// versions refuse this key: remove it before a rollback.
	HideCatalogDuplicates *bool `yaml:"hide_catalog_duplicates,omitempty" json:"hide_catalog_duplicates,omitempty"`
	// KeepCatalogDuplicates lists discovered ids (exact or "prefix*") that
	// stay listed even when hide_catalog_duplicates would hide them. Older
	// gateway versions refuse this key: remove it before a rollback.
	KeepCatalogDuplicates []string `yaml:"keep_catalog_duplicates,omitempty" json:"keep_catalog_duplicates,omitempty"`
}

// ShouldHideCatalogDuplicates reports whether discovery drops relay models
// that duplicate a static/snapshot model under an alias spelling.
func (d RouterBackendDiscoveryConfig) ShouldHideCatalogDuplicates() bool {
	return d.HideCatalogDuplicates == nil || *d.HideCatalogDuplicates
}

// ShouldEnrichStaticModels reports whether discovery refreshes static route
// limits and capabilities when a matching upstream/alias model is discovered.
func (d RouterBackendDiscoveryConfig) ShouldEnrichStaticModels() bool {
	return d.EnrichStaticModels != nil && *d.EnrichStaticModels
}

type RouterBackendDiscoverySourceConfig struct {
	BaseURL              string `yaml:"base_url" json:"base_url"`
	APIKey               string `yaml:"api_key,omitempty" json:"-"`
	OwnedBy              string `yaml:"owned_by,omitempty" json:"owned_by,omitempty"`
	AllowSpillover       bool   `yaml:"allow_spillover,omitempty" json:"allow_spillover,omitempty"`
	HeaderTimeoutSeconds int    `yaml:"header_timeout_s,omitempty" json:"header_timeout_s,omitempty"`
}

type RouterBackendUpstreamConfig struct {
	BaseURL              string `yaml:"base_url" json:"base_url"`
	APIKey               string `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	UpstreamID           string `yaml:"upstream_id,omitempty" json:"upstream_id,omitempty"`
	HeaderTimeoutSeconds int    `yaml:"header_timeout_s,omitempty" json:"header_timeout_s,omitempty"`
	EquivalentGroup      string `yaml:"equivalent_group,omitempty" json:"equivalent_group,omitempty"`
	VerifiedEquivalent   *bool  `yaml:"verified_equivalent,omitempty" json:"verified_equivalent,omitempty"`
	// ZDR marks this leg as zero-data-retention for X-Malibu-Trust: zdr. Set
	// only for an upstream contractually bound to retain nothing.
	ZDR bool `yaml:"zdr,omitempty" json:"zdr,omitempty"`
	// UnlimitedEligible marks this upstream leg as enforcing the Unlimited Plan
	// cost ceiling (e.g. a relay leg). Used when a model has multiple upstreams.
	UnlimitedEligible bool `yaml:"unlimited_eligible,omitempty" json:"unlimited_eligible,omitempty"`
}

// EffectiveAdaptiveScoring reports whether sliding-window upstream scoring with
// KV-locality hysteresis is enabled for multi-upstream routed models.
func (rb RouterBackendConfig) EffectiveAdaptiveScoring() bool {
	return rb.AdaptiveScoring == nil || *rb.AdaptiveScoring
}

// UpstreamsEquivalent reports whether two routed upstreams belong to a verified
// model-equivalent pair so automatic failover, adaptive promotion, TTFT early
// abort, and hedged racing preserve consistent output distributions.
func UpstreamsEquivalent(modelCfg RouterBackendModelConfig, a, b RouterBackendUpstreamConfig) bool {
	if (a.VerifiedEquivalent != nil && !*a.VerifiedEquivalent) ||
		(b.VerifiedEquivalent != nil && !*b.VerifiedEquivalent) {
		return false
	}
	ga := strings.TrimSpace(a.EquivalentGroup)
	gb := strings.TrimSpace(b.EquivalentGroup)
	if ga != "" || gb != "" {
		return ga != "" && gb != "" && strings.EqualFold(ga, gb)
	}
	if a.VerifiedEquivalent != nil && *a.VerifiedEquivalent &&
		b.VerifiedEquivalent != nil && *b.VerifiedEquivalent {
		return true
	}
	aID := strings.TrimSpace(a.UpstreamID)
	if aID == "" {
		aID = strings.TrimSpace(modelCfg.UpstreamID)
	}
	if aID == "" {
		aID = strings.TrimSpace(modelCfg.ID)
	}
	bID := strings.TrimSpace(b.UpstreamID)
	if bID == "" {
		bID = strings.TrimSpace(modelCfg.UpstreamID)
	}
	if bID == "" {
		bID = strings.TrimSpace(modelCfg.ID)
	}
	return ModelsEquivalent(aID, bID)
}

type RouterBackendModelConfig struct {
	ID                        string                        `yaml:"id" json:"id"`
	UpstreamID                string                        `yaml:"upstream_id" json:"upstream_id"`
	Aliases                   []string                      `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	OwnedBy                   string                        `yaml:"owned_by" json:"owned_by,omitempty"`
	BaseURL                   string                        `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKey                    string                        `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	HeaderTimeoutSeconds      int                           `yaml:"header_timeout_s,omitempty" json:"header_timeout_s,omitempty"`
	Upstreams                 []RouterBackendUpstreamConfig `yaml:"upstreams,omitempty" json:"upstreams,omitempty"`
	AllowSpillover            bool                          `yaml:"allow_spillover,omitempty" json:"allow_spillover,omitempty"`
	MaxOutputTokens           int64                         `yaml:"max_output_tokens" json:"max_output_tokens"`
	ContextWindow             int                           `yaml:"context_window" json:"context_window"`
	Vision                    bool                          `yaml:"vision,omitempty" json:"vision,omitempty"`
	AllowRemoteImageURLs      bool                          `yaml:"allow_remote_image_urls,omitempty" json:"allow_remote_image_urls,omitempty"`
	InlineRemoteImageURLs     *bool                         `yaml:"inline_remote_image_urls,omitempty" json:"inline_remote_image_urls,omitempty"`
	ImageTokenBound           int                           `yaml:"image_token_bound,omitempty" json:"image_token_bound,omitempty"`
	Reasoning                 bool                          `yaml:"reasoning" json:"reasoning,omitempty"`
	SupportedReasoningEfforts []string                      `yaml:"supported_reasoning_efforts,omitempty" json:"supported_reasoning_efforts,omitempty"`
	ReasoningEffortMap        map[string]string             `yaml:"reasoning_effort_map,omitempty" json:"reasoning_effort_map,omitempty"`
	ReasoningField            string                        `yaml:"reasoning_field,omitempty" json:"reasoning_field,omitempty"`
	Tools                     bool                          `yaml:"tools" json:"tools,omitempty"`
	CustomTools               *bool                         `yaml:"custom_tools,omitempty" json:"custom_tools,omitempty"`
	Logprobs                  *bool                         `yaml:"logprobs,omitempty" json:"logprobs,omitempty"`
	ResponseFormat            bool                          `yaml:"response_format" json:"response_format,omitempty"`
	CreatedAt                 int64                         `yaml:"created_at,omitempty" json:"created_at,omitempty"`
	DiscoveryEnrich           *bool                         `yaml:"discovery_enrich,omitempty" json:"discovery_enrich,omitempty"`
	// DisableAnthropicNative turns off the Anthropic-native passthrough
	// (cache_control breakpoints and signed thinking blocks) for this route's
	// Claude upstreams without disabling /v1/messages.
	DisableAnthropicNative bool   `yaml:"disable_anthropic_native,omitempty" json:"disable_anthropic_native,omitempty"`
	EHBPEnabled            bool   `yaml:"ehbp_enabled" json:"ehbp_enabled,omitempty"`
	EHBPUpstreamURL        string `yaml:"ehbp_upstream_url" json:"ehbp_upstream_url,omitempty"`
	EHBPInboundToken       string `yaml:"ehbp_inbound_token" json:"ehbp_inbound_token,omitempty"`
	// EHBPEnclaveCache opts this TEE route into tee-router's enclave KV cache
	// (--enclave-cache=vllm-salt): only then does the gateway send the
	// per-credential X-Malibu-Cache-Scope (SPEC-054-R009). Default off.
	EHBPEnclaveCache bool `yaml:"ehbp_enclave_cache,omitempty" json:"ehbp_enclave_cache,omitempty"`
	// ZDR marks the model's own base_url leg (used when Upstreams is empty)
	// as zero-data-retention for X-Malibu-Trust: zdr.
	ZDR bool `yaml:"zdr,omitempty" json:"zdr,omitempty"`
	// FreeAccess marks the gateway-built free access route
	// (router_backend.free_access). Never read from config or a snapshot.
	FreeAccess            bool   `yaml:"-" json:"-"`
	FreeAccessPaidModelID string `yaml:"-" json:"-"`
	FreeAccessMinTier     string `yaml:"-" json:"-"`
}

// EffectiveInlineRemoteImageURLs reports whether the gateway should fetch,
// verify, and base64-inline remote https:// image_url inputs for this model
// before upstream dispatch.
func (m RouterBackendModelConfig) EffectiveInlineRemoteImageURLs() bool {
	return m.InlineRemoteImageURLs != nil && *m.InlineRemoteImageURLs && m.Vision && !m.AllowRemoteImageURLs
}

// EffectiveDiscoveryEnrich reports whether discovery should overwrite static
// route limits and capabilities when this model matches a discovered entry.
func (m RouterBackendModelConfig) EffectiveDiscoveryEnrich(globalEnrich bool) bool {
	if m.DiscoveryEnrich != nil {
		return *m.DiscoveryEnrich
	}
	return globalEnrich
}

// EffectiveCustomTools reports whether native OpenAI ChatCompletionCustomTool
// ("type": "custom") passthrough is enabled for this model.
func (m RouterBackendModelConfig) EffectiveCustomTools() bool {
	if m.CustomTools != nil {
		return *m.CustomTools
	}
	return IsOpenAICustomToolModel(m.ID, m.UpstreamID)
}

// EffectiveLogprobs reports whether OpenAI chat logprobs/top_logprobs
// passthrough is enabled for this model. Any extra candidate IDs are checked
// when Logprobs is not explicitly configured.
func (m RouterBackendModelConfig) EffectiveLogprobs(ids ...string) bool {
	if m.Logprobs != nil {
		return *m.Logprobs
	}
	candidates := make([]string, 0, 2+len(ids))
	candidates = append(candidates, m.ID, m.UpstreamID)
	candidates = append(candidates, ids...)
	return IsLogprobsModel(candidates...)
}

// EffectiveSupportedReasoningEfforts returns the model's supported
// reasoning_effort levels when reasoning is enabled.
func (m RouterBackendModelConfig) EffectiveSupportedReasoningEfforts() []string {
	if len(m.SupportedReasoningEfforts) > 0 {
		out := make([]string, 0, len(m.SupportedReasoningEfforts))
		seen := make(map[string]struct{}, len(m.SupportedReasoningEfforts))
		for _, raw := range m.SupportedReasoningEfforts {
			s := strings.ToLower(strings.TrimSpace(raw))
			if s == "" {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
		if len(out) > 0 {
			return out
		}
	}
	ids := make([]string, 0, 2+len(m.Aliases))
	ids = append(ids, m.ID, m.UpstreamID)
	ids = append(ids, m.Aliases...)
	return DefaultAdvertisedReasoningEfforts(ids...)
}

// EffectiveReasoningField returns the canonical JSON response field carrying
// reasoning tokens emitted by the gateway for reasoning models.
func (m RouterBackendModelConfig) EffectiveReasoningField() string {
	return "reasoning_content"
}

// DecodeSnapshotPublicKeyring validates and decodes Ed25519 public keys used
// to verify signed router_backend route snapshots.
func (rb RouterBackendConfig) DecodeSnapshotPublicKeyring() (map[string]ed25519.PublicKey, error) {
	return DecodeEd25519PublicKeyring("router_backend.snapshot_public_keys", rb.SnapshotPublicKeys)
}

// DecodeEd25519PublicKeyring validates and decodes a key_id -> canonical padded
// base64 32-byte Ed25519 public key map.
func DecodeEd25519PublicKeyring(prefix string, raw map[string]string) (map[string]ed25519.PublicKey, error) {
	keyIDs := make([]string, 0, len(raw))
	for keyID := range raw {
		keyIDs = append(keyIDs, keyID)
	}
	sort.Strings(keyIDs)
	keyring := make(map[string]ed25519.PublicKey, len(raw))
	for _, keyID := range keyIDs {
		if keyID == "" || strings.TrimSpace(keyID) != keyID {
			return nil, fmt.Errorf("%s contains an invalid key ID %q", prefix, keyID)
		}
		encoded := raw[keyID]
		decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || base64.StdEncoding.EncodeToString(decoded) != encoded {
			return nil, fmt.Errorf("%s.%s must be canonical padded base64", prefix, keyID)
		}
		if len(decoded) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("%s.%s must decode to %d bytes", prefix, keyID, ed25519.PublicKeySize)
		}
		keyring[keyID] = ed25519.PublicKey(append([]byte(nil), decoded...))
	}
	return keyring, nil
}

type ListenConfig struct {
	BindAddress string `yaml:"bind_address"`
	Port        int    `yaml:"port"`
}

type ProxyConfig struct {
	TrustedCIDRs []string `yaml:"trusted_cidrs"`
}

type PublicConfig struct {
	BaseURL string `yaml:"base_url"`
}

type CoordinatorConfig struct {
	BuyerURL    string `yaml:"buyer_url"`
	OperatorURL string `yaml:"operator_url"`
	OperatorKey string `yaml:"operator_key"`
	// ServiceToken is the REQUIRED service-to-service credential the
	// gateway sends on UPSTREAM /internal/* calls to the coordinator
	// (M3-2 / SECU-4). After PR #87 item 3 this is the ONLY accepted
	// credential on the coordinator's /internal/routing and
	// /internal/sticky endpoints — the legacy OperatorKey fallback was
	// removed after the 30-day clean-cutover gate in the M3-2 tracker.
	// OperatorKey remains for /poolz proxying (operator-only path).
	// Validate() now requires ServiceToken non-empty.
	ServiceToken string `yaml:"service_token"`
	// PayoutToken is the separate credential the gateway sends on the
	// coordinator seller-ledger (/internal/seller-ledger/*) and account
	// payout (/internal/payout-account/*) routes; it must equal the
	// coordinator's auth.gateway_payout_token. Empty sends ServiceToken
	// there, as before. At least 32 bytes and distinct from every other
	// credential. "env:NAME" with NAME set to an empty value counts as not
	// configured (a deploy may carry the name before the secret); NAME
	// unset is still a load error.
	PayoutToken       string `yaml:"payout_token"`
	PoolzPollInterval int    `yaml:"poolz_poll_interval_s"`
	// RequireSettlementTrailers pins signed finality (SPEC-022 R-12.8):
	// when true, a coordinator 200 (non-streaming or streaming) that carries
	// no finality signed with the service-token MAC is held as
	// missing_settlement_finality_trailer instead of settling from headers
	// or legacy mode. A negotiating coordinator signs every 200. Default false; set it only once the coordinator and
	// gateway that negotiate MAC'd trailers are both deployed, and turn it
	// off before rolling the coordinator back.
	RequireSettlementTrailers bool `yaml:"require_settlement_trailers"`
	// ClientCertPEM / ClientKeyPEM: optional TLS client certificate the
	// gateway presents on every request to the coordinator buyer and
	// operator URLs (mTLS). Base64 (standard encoding) of the PEM, or the
	// PEM itself; both or neither. See CoordinatorConfig.TLSClientConfig.
	ClientCertPEM string `yaml:"client_cert_pem"`
	ClientKeyPEM  string `yaml:"client_key_pem"`
}

type StorageConfig struct {
	Driver string `yaml:"driver"`
	DBPath string `yaml:"db_path"`
	// DemandRetentionHours bounds how long raw demand_events rows are kept
	// (default 24h since SPEC-006 v0.9.188, was 72h; allowed range 1..336
	// hours). It bounds raw demand_events growth on the gateway volume.
	DemandRetentionHours int `yaml:"demand_retention_hours"`
	// Retention runs the background pruner of usage_events and
	// concurrency_reservations (decision log Entry 77A, SPEC-006 §14.3).
	// The retention periods are fixed in code and in the database
	// triggers (35 days / 8 days); only the mode and pacing are set here.
	Retention StorageRetentionConfig `yaml:"retention"`
	// BackgroundWALCheckpoint has a replication primary checkpoint the WAL on
	// a connection of its own (default true). false leaves it to the commits
	// of the write connection. Without a replication role it does nothing.
	BackgroundWALCheckpoint bool `yaml:"background_wal_checkpoint"`
	// SlowStepWarnMS is the slow-step warning threshold for gateway.db
	// maintenance and prune steps: a step this slow logs one rate-limited
	// sqlite_slow_step warning (operation name, duration, row count; never
	// ids). Default 500, in [0, 600000]; 0 turns the warnings off.
	SlowStepWarnMS int `yaml:"slow_step_warn_ms"`
}

// DefaultSlowStepWarnMS is the default of storage.slow_step_warn_ms, and
// MaxSlowStepWarnMS its upper bound (10 minutes).
const (
	DefaultSlowStepWarnMS = 500
	MaxSlowStepWarnMS     = 600000
)

// StorageRetentionConfig sets each table's retention mode and the pruner's
// pacing. Modes: "off" (default), "dry_run" (count rows past the floor,
// delete nothing) and "delete".
type StorageRetentionConfig struct {
	ConcurrencyReservations string `yaml:"concurrency_reservations"`
	UsageEvents             string `yaml:"usage_events"`
	// IntervalMinutes is the time between passes (default 60).
	IntervalMinutes int `yaml:"interval_minutes"`
	// BatchSize is the rows per write transaction (default 250, max 1000).
	BatchSize int `yaml:"batch_size"`
	// BatchPauseMillis is the sleep between write transactions (default 250).
	BatchPauseMillis int `yaml:"batch_pause_ms"`
	// MaxRowsPerPass caps one pass per table (default 100000).
	MaxRowsPerPass int `yaml:"max_rows_per_pass"`
}

// RetentionModeValid reports whether mode is a storage.retention mode.
func RetentionModeValid(mode string) bool {
	switch mode {
	case "off", "dry_run", "delete":
		return true
	}
	return false
}

func (r StorageRetentionConfig) validate() error {
	if !RetentionModeValid(r.ConcurrencyReservations) {
		return fmt.Errorf("storage.retention.concurrency_reservations must be off, dry_run or delete")
	}
	if !RetentionModeValid(r.UsageEvents) {
		return fmt.Errorf("storage.retention.usage_events must be off, dry_run or delete")
	}
	if r.IntervalMinutes < 5 || r.IntervalMinutes > 24*60 {
		return fmt.Errorf("storage.retention.interval_minutes must be between 5 and 1440")
	}
	if r.BatchSize < 1 || r.BatchSize > 1000 {
		return fmt.Errorf("storage.retention.batch_size must be between 1 and 1000")
	}
	if r.BatchPauseMillis < 0 || r.BatchPauseMillis > 10_000 {
		return fmt.Errorf("storage.retention.batch_pause_ms must be between 0 and 10000")
	}
	if r.MaxRowsPerPass < r.BatchSize || r.MaxRowsPerPass > 10_000_000 {
		return fmt.Errorf("storage.retention.max_rows_per_pass must be between batch_size and 10000000")
	}
	return nil
}

type AuthConfig struct {
	KeyPrefix           string               `yaml:"key_prefix"`
	KeyHash             string               `yaml:"key_hash"`
	KeyHashSecret       string               `yaml:"key_hash_secret"`
	GitHubOAuthEnabled  bool                 `yaml:"github_oauth_enabled"`
	GoogleOAuthEnabled  bool                 `yaml:"google_oauth_enabled"`
	AppleAuthEnabled    bool                 `yaml:"apple_auth_enabled"`
	Apple               AppleAuthConfig      `yaml:"apple"`
	EmailOTPAuthEnabled bool                 `yaml:"email_otp_auth_enabled"`
	OAuth               OAuthConfig          `yaml:"oauth"`
	Demo                DemoConfig           `yaml:"demo"`
	WalletSessions      WalletSessionsConfig `yaml:"wallet_sessions"`
	WholesaleAccountIDs []string             `yaml:"wholesale_account_ids"`
}

type WalletSessionsConfig struct {
	Enabled                          bool              `yaml:"enabled"`
	BearerPrefix                     string            `yaml:"bearer_prefix"`
	MaxSessionTTLSeconds             int               `yaml:"max_session_ttl_seconds"`
	MaxChallengeTTLSeconds           int               `yaml:"max_challenge_ttl_seconds"`
	MaxTotalTokenCap                 int64             `yaml:"max_total_token_cap"`
	MaxPerRequestTokenCap            int64             `yaml:"max_per_request_token_cap"`
	MaxActiveSessionsPerAccount      int               `yaml:"max_active_sessions_per_account"`
	MaxActiveSessionsPerWallet       int               `yaml:"max_active_sessions_per_wallet"`
	ChallengeIssuancePerIPPerHour    int               `yaml:"challenge_issuance_per_ip_per_hour"`
	SessionIssuancePerAccountPerHour int               `yaml:"session_issuance_per_account_per_hour"`
	ChallengeBodyBytes               int64             `yaml:"challenge_body_bytes"`
	RegistrationBodyBytes            int64             `yaml:"registration_body_bytes"`
	BearerHashKeys                   map[string]string `yaml:"bearer_hash_keys"`
	CurrentBearerHashKeyID           string            `yaml:"current_bearer_hash_key_id"`
	PreviousBearerHashKeyIDs         []string          `yaml:"previous_bearer_hash_key_ids"`
	RetiringBearerHashKeyIDs         []string          `yaml:"retiring_bearer_hash_key_ids"`
	AllowUnsafeKeyRetirement         bool              `yaml:"allow_unsafe_key_retirement"`
	WalletFingerprintSecret          string            `yaml:"wallet_fingerprint_secret"`
	WalletFingerprintSecretVersion   string            `yaml:"wallet_fingerprint_secret_version"`
	SignatureMaxAgeSeconds           int               `yaml:"signature_max_age_seconds"`
	SignatureMaxFutureSkewSeconds    int               `yaml:"signature_max_future_skew_seconds"`
	MetadataRequestsPerMinute        int               `yaml:"metadata_requests_per_minute"`
	ReplayMaxRowsPerSession          int               `yaml:"replay_max_rows_per_session"`
	ReplayMaxBytesPerSession         int64             `yaml:"replay_max_bytes_per_session"`
}

type OAuthConfig struct {
	CallbackAllowlist []string          `yaml:"callback_allowlist"`
	ReturnToAllowlist []string          `yaml:"return_to_allowlist"`
	StateMaxPerIP     int               `yaml:"state_max_per_ip"`
	GitHub            GitHubOAuthConfig `yaml:"github"`
	Google            GoogleOAuthConfig `yaml:"google"`
}

type AppleAuthConfig struct {
	AllowedAudiences []string `yaml:"allowed_audiences"`
	JWKSURL          string   `yaml:"jwks_url"`
	Issuer           string   `yaml:"issuer"`
}

type GoogleOAuthConfig struct {
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	AuthorizeURL string `yaml:"authorize_url"`
	TokenURL     string `yaml:"token_url"`
	UserInfoURL  string `yaml:"userinfo_url"`
}

type GitHubOAuthConfig struct {
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	AuthorizeURL string `yaml:"authorize_url"`
	TokenURL     string `yaml:"token_url"`
	UserURL      string `yaml:"user_url"`
	// EmailsURL is GitHub's GET /user/emails (scope user:email). It is read
	// only when /user returns no public email, and a failure never fails the
	// sign-in.
	EmailsURL string `yaml:"emails_url"`
}

type DemoConfig struct {
	SigningSecret string `yaml:"signing_secret"`
}

type QuotasConfig struct {
	AccountDailyTokens          int64 `yaml:"account_daily_tokens"`
	DemoDailyTokensPerIP        int64 `yaml:"demo_daily_tokens_per_ip"`
	DemoSessionsPerIPPerHour    int   `yaml:"demo_sessions_per_ip_per_hour"`
	AccountConcurrency          int   `yaml:"account_concurrency"`
	WholesaleAccountConcurrency int   `yaml:"wholesale_account_concurrency"`
	AccountRequestRatePerSecond int   `yaml:"account_request_rate_per_second"`
	DemoConcurrency             int   `yaml:"demo_concurrency"`
	// SignupAccountsPerIPPerDay caps new accounts per client IP (IPv6 /64)
	// over 24h on POST /v1/signup/instant (surface signup_instant) and on
	// keyless prepaid-account creation (surface signup). GitHub and wallet
	// sign-up each have their own bucket below, so traffic on one rail never
	// spends another rail's slots.
	SignupAccountsPerIPPerDay int `yaml:"signup_accounts_per_ip_per_day"`
	// GitHubSignupAccountsPerIPPerDay caps new GitHub OAuth accounts per
	// client IP (IPv6 /64) over 24h (surface signup_github). Each one needs
	// its own GitHub account; the higher default lets many people share one
	// egress address (iCloud Private Relay, VPNs, office NAT).
	GitHubSignupAccountsPerIPPerDay int `yaml:"github_signup_accounts_per_ip_per_day"`
	// GitHubSignupAccountsPerSubnetPerDay caps them per IPv4 /24 or IPv6 /48,
	// and GitHubSignupGlobalPerDay network-wide, over 24h.
	GitHubSignupAccountsPerSubnetPerDay int `yaml:"github_signup_accounts_per_subnet_per_day"`
	GitHubSignupGlobalPerDay            int `yaml:"github_signup_global_per_day"`
	// GoogleSignupAccountsPerIPPerDay, GoogleSignupAccountsPerSubnetPerDay,
	// and GoogleSignupGlobalPerDay cap new Google OAuth accounts over 24h
	// (surface signup_google) in their own isolated buckets.
	GoogleSignupAccountsPerIPPerDay     int `yaml:"google_signup_accounts_per_ip_per_day"`
	GoogleSignupAccountsPerSubnetPerDay int `yaml:"google_signup_accounts_per_subnet_per_day"`
	GoogleSignupGlobalPerDay            int `yaml:"google_signup_global_per_day"`
	AppleSignupAccountsPerIPPerDay      int `yaml:"apple_signup_accounts_per_ip_per_day"`
	AppleSignupAccountsPerSubnetPerDay  int `yaml:"apple_signup_accounts_per_subnet_per_day"`
	AppleSignupGlobalPerDay             int `yaml:"apple_signup_global_per_day"`
	EmailSignupAccountsPerIPPerDay      int `yaml:"email_signup_accounts_per_ip_per_day"`
	EmailSignupAccountsPerSubnetPerDay  int `yaml:"email_signup_accounts_per_subnet_per_day"`
	EmailSignupGlobalPerDay             int `yaml:"email_signup_global_per_day"`
	// WalletSignupAccountsPerIPPerDay caps new wallet sign-in accounts per
	// client IP (IPv6 /64) over 24h (surface signup_wallet). A wallet keypair
	// costs nothing to make and each new account gets the free daily
	// allowance, so the per-subnet and global caps below bound farming.
	WalletSignupAccountsPerIPPerDay     int `yaml:"wallet_signup_accounts_per_ip_per_day"`
	WalletSignupAccountsPerSubnetPerDay int `yaml:"wallet_signup_accounts_per_subnet_per_day"`
	WalletSignupGlobalPerDay            int `yaml:"wallet_signup_global_per_day"`
	// InstantSignupPerSubnetPerDay caps POST /v1/signup/instant accounts per
	// IPv4 /24 or IPv6 /48 over 24h (SPEC-006-R031).
	InstantSignupPerSubnetPerDay int `yaml:"instant_signup_per_subnet_per_day"`
	// InstantSignupPerEmailPerDay caps instant-signup accounts per normalized
	// email over 24h; an attempt refused because the email already has an
	// account also spends a slot.
	InstantSignupPerEmailPerDay int `yaml:"instant_signup_per_email_per_day"`
	// InstantSignupGlobalPerDay caps instant-signup accounts across all
	// clients over 24h. Refused attempts spend no slot.
	InstantSignupGlobalPerDay int `yaml:"instant_signup_global_per_day"`
	// InstantSignupConcurrency and InstantSignupRequestRatePerSecond bound an
	// instant-signup account (acct_inst_ id) until the coordinator reports a
	// positive prepaid balance for it (SPEC-006-R031).
	InstantSignupConcurrency          int `yaml:"instant_signup_concurrency"`
	InstantSignupRequestRatePerSecond int `yaml:"instant_signup_request_rate_per_second"`
	// FreeAccountConcurrency caps concurrent in-flight requests per account
	// serving on free daily allowance without spendable paid/promo credit
	// (covering regular GitHub/wallet free accounts as well as acct_inst_*).
	// Paid/funded, wholesale, and model-exempt accounts keep normal limits.
	// 0 disables the free-tier concurrency cap.
	FreeAccountConcurrency int `yaml:"free_account_concurrency"`
	// ReaperIntervalHours is the cadence of terminal quota_reservations
	// retention and the SPEC-022 stale settlement-hold age-out. Expiry of
	// stale active holds runs on its own one-minute sweep (cmd/gateway
	// reservationExpirySweepInterval) and inside each admission for the
	// admitted account.
	ReaperIntervalHours    uint `yaml:"reaper_interval_hours"`
	ReservationMaxAgeHours uint `yaml:"reservation_max_age_hours"`
	// StaleSettlementHoldGraceHours is how long past its expiry a SPEC-022
	// settlement hold in operator review for coordinator_finality_not_found
	// stays active before the reaper re-checks it with the coordinator and,
	// on a fresh authoritative not-found, moves it to stale_held (terminal,
	// no debit). That ends reconciler retries and clears the review backlog;
	// the hold's own daily window has long passed, so today's quota is not
	// affected. 0 disables the age-out; otherwise it must be at least 24.
	StaleSettlementHoldGraceHours uint `yaml:"stale_settlement_hold_grace_hours"`
	// IdlessDedupeWindowSeconds bounds how long after attempt 1's terminal
	// an identical, id-less re-send is treated as a retry of that attempt
	// (issue #762). 0 DISABLES id-less dedupe entirely — the operator kill
	// switch that restores the pre-#762 bill-every-attempt behavior.
	IdlessDedupeWindowSeconds uint `yaml:"idless_dedupe_window_seconds"`
	// WalletFreeTier controls automatic promotion of wallet-only prepaid
	// accounts to quota_class='default' via on-chain real-wallet checks at
	// sign-in (Option A) and cumulative paid deposits (Option B).
	WalletFreeTier WalletFreeTierConfig `yaml:"wallet_free_tier"`
}

// WalletFreeTierConfig configures Sybil-resistant eligibility for granting the
// daily free token tier to wallet-only (evm/solana) accounts.
type WalletFreeTierConfig struct {
	MinDepositUSD                float64 `yaml:"min_deposit_usd"`
	EthMainnetRPCURL             string  `yaml:"eth_mainnet_rpc_url"`
	BaseRPCURL                   string  `yaml:"base_rpc_url"`
	SolanaRPCURL                 string  `yaml:"solana_rpc_url"`
	MinEthMainnetNonce           uint64  `yaml:"min_eth_mainnet_nonce"`
	MinEthBalanceWei             string  `yaml:"min_eth_balance_wei"`
	MinUSDCBalanceMicros         uint64  `yaml:"min_usdc_balance_micros"`
	MinSolLamports               uint64  `yaml:"min_sol_lamports"`
	BaseLookbackBlocks           uint64  `yaml:"base_lookback_blocks"`
	OnChainTimeoutMS             int     `yaml:"onchain_timeout_ms"`
	OnChainGrantsPerIPPerDay     int     `yaml:"onchain_grants_per_ip_per_day"`
	OnChainGrantsPerSubnetPerDay int     `yaml:"onchain_grants_per_subnet_per_day"`
	OnChainGrantsGlobalPerDay    int     `yaml:"onchain_grants_global_per_day"`
}

type LimitsConfig struct {
	MaxTokensPerRequest          int64 `yaml:"max_tokens_per_request"`
	DemoMaxTokensPerRequest      int64 `yaml:"demo_max_tokens_per_request"`
	MaxFeedbackCommentBytes      int   `yaml:"max_feedback_comment_bytes"`
	MaxFeedbackBodyBytes         int64 `yaml:"max_feedback_body_bytes"`
	FeedbackRequestsPerIPPerHour int   `yaml:"feedback_requests_per_ip_per_hour"`
	RequestBodyBytes             int64 `yaml:"request_body_bytes"`
	// InflightRequestBodyBytes bounds the chat request-body bytes all
	// in-flight requests hold together (bodies stay in memory until the
	// request ends); image uploads get a separate third of it. Bytes are
	// charged as they arrive; above half of it, one account holds at most a
	// quarter. A request whose bytes do not fit is refused with a retryable
	// 503 gateway_busy. Read at start. Default 192 MiB (SPEC-006 v0.9.188).
	InflightRequestBodyBytes int64 `yaml:"inflight_request_body_bytes"`
	// ModelMaxOutputTokens overrides max_tokens_per_request for one model
	// (SPEC-006 §5.4). Keys match model ids the way coordinator routing
	// does (ModelKeysEquivalent), so one entry covers a model's aliases.
	// A model without an entry keeps max_tokens_per_request.
	ModelMaxOutputTokens map[string]int64 `yaml:"model_max_output_tokens"`
	// ModelSharedConcurrency reserves a model's remaining slots for the
	// exempt accounts (SPEC-006 §5.4). Keys match like ModelMaxOutputTokens.
	ModelSharedConcurrency map[string]ModelSharedConcurrency `yaml:"model_shared_concurrency"`
}

// ModelSharedConcurrency caps the requests that all accounts outside
// ExemptAccountIDs may together have in flight on one model.
type ModelSharedConcurrency struct {
	MaxInFlight int `yaml:"max_in_flight"`
	// LongPromptMaxInFlight bounds how many of those requests may have an
	// estimated prompt of LongPromptTokens or more. Both 0 is no such bound.
	LongPromptTokens      int64    `yaml:"long_prompt_tokens"`
	LongPromptMaxInFlight int      `yaml:"long_prompt_max_in_flight"`
	ExemptAccountIDs      []string `yaml:"exempt_account_ids"`
}

// ModelMaxOutputTokensCeiling bounds limits.model_max_output_tokens values so
// a typo cannot turn one request into an unbounded quota reservation.
const ModelMaxOutputTokensCeiling int64 = 262144

// ExplicitModelMaxOutputTokens returns any configured per-model override for
// model without falling back to MaxTokensPerRequest.
func (l LimitsConfig) ExplicitModelMaxOutputTokens(model string) (int64, bool) {
	if len(l.ModelMaxOutputTokens) > 0 {
		want := NormalizeModelKey(model)
		if want != "" {
			for key, limit := range l.ModelMaxOutputTokens {
				if NormalizeModelKey(key) == want {
					return limit, true
				}
			}
		}
	}
	return 0, false
}

// MaxOutputTokensForModel returns the buyer output-token limit for model:
// its limits.model_max_output_tokens entry, else max_tokens_per_request.
func (l LimitsConfig) MaxOutputTokensForModel(model string) int64 {
	if limit, ok := l.ExplicitModelMaxOutputTokens(model); ok {
		return limit
	}
	return l.MaxTokensPerRequest
}

type KillSwitchConfig struct {
	DemoOnly     bool `yaml:"demo_only"`
	AllPublicAPI bool `yaml:"all_public_api"`
	// InstantSignupOff closes SPEC-006-R031 POST /v1/signup/instant at runtime.
	InstantSignupOff bool `yaml:"instant_signup_off"`
	// SellerMarketplaceOff stops the SPEC-056 /v1/seller/* API and seller
	// routing at runtime; payouts are paused separately in the Coordinator.
	SellerMarketplaceOff bool `yaml:"seller_marketplace_off"`
}

type CapacityConfig struct {
	MonthlyBudgetUSD               int64 `yaml:"monthly_budget_usd"`
	ReadyProviderDegradedThreshold int   `yaml:"ready_provider_degraded_threshold"`
	ProjectedCostTier1Percent      int   `yaml:"projected_cost_tier1_percent"`
	TierCooldownSeconds            int   `yaml:"tier_cooldown_seconds"`
}

type TimeoutsConfig struct {
	CoordinatorRequestSeconds       int `yaml:"coordinator_request_seconds"`
	CoordinatorHeaderTimeoutSeconds int `yaml:"coordinator_header_timeout_seconds"`
	// Issue #760 per-phase deadlines. These replace the single flat
	// request wall on the STREAMING path; the non-streaming path keeps a
	// flat wall (non_stream_request_seconds). YAML-only by design — the
	// env: resolver is secrets-only, so there are no env overrides here.
	//
	// CoordinatorConnectSeconds bounds TCP dial + TLS handshake to the
	// coordinator (transport-level, per connection attempt).
	CoordinatorConnectSeconds int `yaml:"coordinator_connect_seconds"`
	// CoordinatorAdmissionSeconds bounds gateway first-byte-of-request to
	// coordinator response headers, ACROSS the 503/502 retry loop.
	CoordinatorAdmissionSeconds int `yaml:"coordinator_admission_seconds"`
	// FirstTokenSeconds (0 = derive: min(120, coordinator_header_timeout_
	// seconds)) bounds response headers to the first
	// content-bearing delta on a streaming response.
	FirstTokenSeconds int `yaml:"first_token_seconds"`
	// FirstTokenPrefillTokensPerSecond scales the first-token budget with
	// the prompt (SPEC-006-R026): first_token + estimated prompt tokens /
	// this rate, capped by stream_ceiling_max_seconds. The same prefill
	// allowance raises the stream ceiling (§17.5.1). 0 disables scaling.
	FirstTokenPrefillTokensPerSecond int `yaml:"first_token_prefill_tokens_per_second"`
	// StreamCeiling* derive the hard streaming safety bound from the
	// request's max_tokens: clamp(floor + max_tokens*per_token,
	// >= coordinator_request_seconds, <= max).
	StreamCeilingFloorSeconds int `yaml:"stream_ceiling_floor_seconds"`
	StreamCeilingPerTokenMS   int `yaml:"stream_ceiling_per_token_ms"`
	StreamCeilingMaxSeconds   int `yaml:"stream_ceiling_max_seconds"`
	// FreeStreamMaxSeconds caps the streaming wall-time ceiling for accounts
	// serving on free daily allowance without spendable paid/promo credit.
	// Paid/funded, wholesale, and model-exempt accounts keep the full ceiling.
	// 0 disables the free-tier stream cap.
	FreeStreamMaxSeconds int `yaml:"free_stream_max_seconds"`
	// NonStreamRequestSeconds is the flat wall retained for non-streaming
	// requests, where the coordinator buffers the whole response and there
	// are no intermediate phases to observe. 0 (the default) inherits
	// coordinator_request_seconds, so a pre-#760 config that raised only the
	// legacy wall keeps its non-streaming bound unchanged.
	NonStreamRequestSeconds int `yaml:"non_stream_request_seconds"`
	StreamingIdleMS         int `yaml:"streaming_idle_ms"`
	// DecodeIdleSharedPrefillMaxMS caps the decode-idle allowance granted
	// while another row on a shared provider may be prefilling the served
	// context (SPEC-006-R026): context tokens /
	// first_token_prefill_tokens_per_second, at most this value, never below
	// streaming_idle_ms. 0 disables the context allowance without touching
	// first-token scaling.
	DecodeIdleSharedPrefillMaxMS int `yaml:"decode_idle_shared_prefill_max_ms"`
}

type SettlementConfig struct {
	ReconcileEnabled               bool `yaml:"reconcile_enabled"`
	ReconcileIntervalSeconds       int  `yaml:"reconcile_interval_s"`
	ReconcileBatchLimit            int  `yaml:"reconcile_batch_limit"`
	ReconcileRequestTimeoutSeconds int  `yaml:"reconcile_request_timeout_s"`

	// Issue #763 durable settlement journal. Every knob defaults to a
	// working value in Default(), and Load() decodes YAML ON TOP of
	// Default(), so a pre-#763 config that sets none of these boots with the
	// journal on — the same back-compat mechanism reconcile_enabled relies
	// on.
	//
	// JournalEnabled mirrors ReconcileEnabled: Validate REQUIRES true. The
	// journal is the only thing standing between an after-commit settle
	// failure and an unbillable delivered request, so disabling it is not an
	// operator-tunable posture.
	JournalEnabled bool `yaml:"journal_enabled"`
	// JournalDir defaults to <dir of storage.db_path>/settlement-journal.
	// See Config.SettlementJournalDir.
	JournalDir string `yaml:"journal_dir"`
	// JournalFsync controls the per-effect fsync. Validate requires true:
	// without it the journal survives a process crash but NOT a power loss,
	// which is most of the point. The field exists as an escape hatch for
	// throwaway environments that construct Config directly (tests,
	// benchmarks) and never call Validate.
	JournalFsync bool `yaml:"journal_fsync"`
	// JournalSegmentMaxBytes bounds one segment file.
	JournalSegmentMaxBytes int64 `yaml:"journal_segment_max_bytes"`
	// JournalMaxTotalBytes is the HARD cap across all segments. Past it the
	// journal refuses records with a CRITICAL log instead of filling the
	// disk out from under sqlite (settlement still runs: journal writes are
	// fail-open).
	JournalMaxTotalBytes int64 `yaml:"journal_max_total_bytes"`
	// JournalRetentionHours bounds how long a fully-sealed, quarantine-free
	// segment is kept before pruning. Segments holding an unsealed or
	// quarantined effect are never pruned, whatever their age. The default
	// (1 h) keeps the retained journal under half of JournalMaxTotalBytes at
	// 300k routed requests/hour (common case) and keeps the in-memory journal
	// index, which holds every effect key in the retained journal, small;
	// see SPEC-006 v0.9.186 and TestJournalDefaultsHoldPlanningLoadWithinRetention.
	JournalRetentionHours int `yaml:"journal_retention_hours"`
	// JournalRecoveryIntervalSeconds paces the recovery loop. It is
	// deliberately its OWN knob rather than a reuse of
	// reconcile_interval_s: the SPEC-022 reconciler talks to the
	// coordinator, this pass only touches local disk plus the local DB.
	JournalRecoveryIntervalSeconds int `yaml:"journal_recovery_interval_s"`
	// JournalRecoveryBatchLimit bounds effects re-driven per pass. The store
	// runs at MaxOpenConns=1, so an unbounded pass would stall the money
	// path behind recovery work.
	JournalRecoveryBatchLimit int `yaml:"journal_recovery_batch_limit"`
	// JournalRecoveryGraceSeconds holds back effects written within the
	// window, so recovery cannot race a settle that is still in flight on
	// its request goroutine.
	JournalRecoveryGraceSeconds int `yaml:"journal_recovery_grace_s"`
}

type CORSConfig struct {
	AllowedOrigins []string `yaml:"allowed_origins"`
}

type RoutingConfig struct {
	StickyEnabled bool `yaml:"sticky_enabled"`
	StickyTTLS    int  `yaml:"sticky_ttl_s"`
}

type Retry503Config struct {
	Enabled                  bool `yaml:"enabled"`
	RetryNoProviderAvailable bool `yaml:"retry_no_provider_available"`
	MaxAttempts              int  `yaml:"max_attempts"`
	BackoffBaseMs            int  `yaml:"backoff_base_ms"`
	BackoffMaxMs             int  `yaml:"backoff_max_ms"`
}

type ExplorerConfig struct {
	Enabled bool `yaml:"enabled"`
}

// PrivacyClassConfig is the SPEC-049 gateway feature. Default-off.
// Enabled requires RelayBlindRequests.Enabled; validation rejects the
// combination where privacy is on and relay-blind is off.
//
// CodeBoundDisclosureStrings selects the SPEC-049-R020 code_bound_attested
// string set the gateway emits: PrivacyDisclosureStringsV050 (the default,
// also when empty) or PrivacyDisclosureStringsV0110, which describes
// split-engine mode. Select 0.11.0 only after buyer clients that accept both
// sets are released: a client that knows only 0.5.0 rejects the response.
type PrivacyClassConfig struct {
	Enabled                    bool   `yaml:"enabled"`
	CodeBoundDisclosureStrings string `yaml:"code_bound_disclosure_strings"`
}

// SPEC-049-R020 code_bound_attested string sets.
const (
	PrivacyDisclosureStringsV050  = "0.5.0"
	PrivacyDisclosureStringsV0110 = "0.11.0"
)

type FeaturesConfig struct {
	ResponsesAPIEnabled      bool                     `yaml:"responses_api_enabled"`
	AnthropicMessagesEnabled bool                     `yaml:"anthropic_messages_enabled"`
	PublicModelIDsEnabled    *bool                    `yaml:"public_model_ids_enabled,omitempty"`
	RelayBlindRequests       RelayBlindRequestsConfig `yaml:"relay_blind_requests"`
	PrivacyClass             PrivacyClassConfig       `yaml:"privacy_class"`
	TrustedPools             TrustedPoolsConfig       `yaml:"trusted_pools"`
	EHBP                     EHBPConfig               `yaml:"ehbp"`
	InstantSignup            InstantSignupConfig      `yaml:"instant_signup"`
	DeviceAuth               DeviceAuthConfig         `yaml:"device_auth"`
	AppAttestGuest           AppAttestGuestConfig     `yaml:"app_attest_guest"`
	// SubscriptionBanMatchingEnabled sends the coordinator keyed hashes of an
	// account's sign-ins on the plan routes, for the coordinator setting
	// prepaid.subscription_ban_matching_enabled (SPEC-005 §2.1k item 12). Off by
	// default: no hash is made or sent. Read at startup.
	SubscriptionBanMatchingEnabled bool `yaml:"subscription_ban_matching_enabled"`
}

// AppAttestGuestConfig configures SPEC-006-R046 guest chat for the Malibu
// iPhone app: a signed-out app proves with Apple App Attest that it is a
// genuine app on genuine Apple hardware and gets a gated guest key with a
// small free daily quota on one sealed TEE model, paid for by Malibu.
// Every switch is off by default.
//
// AppIDs is a comma-separated list of App IDs ("<team prefix>.<bundle id>")
// whose attestations are accepted; it is set only from the private deploy
// environment ("env:NAME") and never in public config. AllowDevelopment
// accepts the development App Attest environment (tests and staging only;
// the production compose check refuses it). UnfundedAccounts serves the
// same free lane to a signed-in account key linked to an attested device
// when it cannot pay; guests cannot be turned on without it, so a
// signed-in account never has less than a guest.
type AppAttestGuestConfig struct {
	Enabled                  bool   `yaml:"enabled"`
	AppIDs                   string `yaml:"app_ids"`
	AllowDevelopment         bool   `yaml:"allow_development"`
	UnfundedAccounts         bool   `yaml:"unfunded_accounts"`
	Model                    string `yaml:"model"`
	PerDeviceDailyMessages   int    `yaml:"per_device_daily_messages"`
	GlobalDailyMessages      int    `yaml:"global_daily_messages"`
	NewDeviceSharePercent    int    `yaml:"new_device_share_percent"`
	GlobalDailyNewDevices    int    `yaml:"global_daily_new_devices"`
	NewDevicesPerIPPerDay    int    `yaml:"new_devices_per_ip_per_day"`
	MintsPerDevicePerDay     int    `yaml:"mints_per_device_per_day"`
	MaxGiveBacksPerDevice    int    `yaml:"max_give_backs_per_device"`
	FreeMaxOutputTokens      int    `yaml:"free_max_output_tokens"`
	FreeMaxRequestBytes      int64  `yaml:"free_max_request_bytes"`
	FreeMaxInFlight          int    `yaml:"free_max_in_flight"`
	FreeMaxSeconds           int    `yaml:"free_max_seconds"`
	GuestKeyTTLMinutes       int    `yaml:"guest_key_ttl_minutes"`
	ChallengePerIPPerMinute  int    `yaml:"challenge_per_ip_per_minute"`
	MintPerIPPerMinute       int    `yaml:"mint_per_ip_per_minute"`
	ChallengeGlobalPerMinute int    `yaml:"challenge_global_per_minute"`
	MintGlobalPerMinute      int    `yaml:"mint_global_per_minute"`
}

// AppAttestGuestAppIDPattern is the shape of one accepted App ID: a
// ten-character team prefix, a dot, and a reverse-DNS bundle id.
var appAttestGuestAppIDPattern = regexp.MustCompile(`^[A-Z0-9]{10}\.[A-Za-z0-9][A-Za-z0-9.-]{0,154}$`)

// AppIDList returns the configured App IDs, trimmed, without empties.
func (a AppAttestGuestConfig) AppIDList() []string {
	var out []string
	for _, id := range strings.Split(a.AppIDs, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// NewDeviceDailyMessages is the new-device share of the global cap.
func (a AppAttestGuestConfig) NewDeviceDailyMessages() int {
	n := a.GlobalDailyMessages * a.NewDeviceSharePercent / 100
	if n < 1 && a.GlobalDailyMessages > 0 && a.NewDeviceSharePercent > 0 {
		n = 1
	}
	return n
}

func (a AppAttestGuestConfig) validate() error {
	if !a.Enabled {
		return nil
	}
	ids := a.AppIDList()
	if len(ids) == 0 {
		return fmt.Errorf("features.app_attest_guest.app_ids must list at least one App ID when enabled")
	}
	for _, id := range ids {
		if !appAttestGuestAppIDPattern.MatchString(id) {
			return fmt.Errorf("features.app_attest_guest.app_ids: %q is not <team prefix>.<bundle id>", id)
		}
	}
	if !a.UnfundedAccounts {
		return fmt.Errorf("features.app_attest_guest.unfunded_accounts must be true when guests are enabled (a signed-in account must never have less than a guest)")
	}
	if !gatedkey.ModelListed(a.Model) {
		return fmt.Errorf("features.app_attest_guest.model must be on the gated-key model list")
	}
	for _, v := range []struct {
		name string
		n    int64
	}{
		{"per_device_daily_messages", int64(a.PerDeviceDailyMessages)},
		{"global_daily_messages", int64(a.GlobalDailyMessages)},
		{"new_device_share_percent", int64(a.NewDeviceSharePercent)},
		{"global_daily_new_devices", int64(a.GlobalDailyNewDevices)},
		{"new_devices_per_ip_per_day", int64(a.NewDevicesPerIPPerDay)},
		{"mints_per_device_per_day", int64(a.MintsPerDevicePerDay)},
		{"free_max_output_tokens", int64(a.FreeMaxOutputTokens)},
		{"free_max_request_bytes", a.FreeMaxRequestBytes},
		{"free_max_in_flight", int64(a.FreeMaxInFlight)},
		{"free_max_seconds", int64(a.FreeMaxSeconds)},
		{"guest_key_ttl_minutes", int64(a.GuestKeyTTLMinutes)},
		{"challenge_per_ip_per_minute", int64(a.ChallengePerIPPerMinute)},
		{"mint_per_ip_per_minute", int64(a.MintPerIPPerMinute)},
		{"challenge_global_per_minute", int64(a.ChallengeGlobalPerMinute)},
		{"mint_global_per_minute", int64(a.MintGlobalPerMinute)},
	} {
		if v.n <= 0 {
			return fmt.Errorf("features.app_attest_guest.%s must be > 0 when enabled", v.name)
		}
	}
	if a.MaxGiveBacksPerDevice < 0 {
		return fmt.Errorf("features.app_attest_guest.max_give_backs_per_device must be >= 0")
	}
	if a.NewDeviceSharePercent > 100 {
		return fmt.Errorf("features.app_attest_guest.new_device_share_percent must be <= 100")
	}
	if a.GuestKeyTTLMinutes > 7*24*60 {
		return fmt.Errorf("features.app_attest_guest.guest_key_ttl_minutes must be <= 10080")
	}
	if a.FreeMaxRequestBytes > 4<<20 {
		return fmt.Errorf("features.app_attest_guest.free_max_request_bytes must be <= 4 MiB")
	}
	return nil
}

// DeviceAuthConfig configures SPEC-006-R040 RFC 8628 device authorization
// (/v1/auth/device/*, malibu-core#300): a CLI or agent gets an API key after
// the buyer approves it in Console. Default-off.
//
// VerificationURI is the Console connect page shown to the buyer; the
// user code is appended as ?code= for verification_uri_complete.
// MaxLive caps live (unexpired) authorizations across all clients.
// StartPerIPPerMinute and PollPerIPPerMinute bound start and poll per
// client (an IPv4 address or an IPv6 /64); StartPerSubnetPerMinute bounds
// start per IPv4 /24 or IPv6 /48. DecidePerAccountPerMinute bounds lookup
// and approve per account (and, at three times the value, per client).
// MaxActiveKeysPerAccount is the most active API keys an account may hold
// for a device approval to add one. MaxLivePerSubnet caps live
// authorizations started from one IPv4 /24 or IPv6 /48, so filling MaxLive
// takes MaxLive/MaxLivePerSubnet subnets.
type DeviceAuthConfig struct {
	Enabled                   bool   `yaml:"enabled"`
	VerificationURI           string `yaml:"verification_uri"`
	MaxLive                   int    `yaml:"max_live"`
	StartPerIPPerMinute       int    `yaml:"start_per_ip_per_minute"`
	StartPerSubnetPerMinute   int    `yaml:"start_per_subnet_per_minute"`
	PollPerIPPerMinute        int    `yaml:"poll_per_ip_per_minute"`
	DecidePerAccountPerMinute int    `yaml:"decide_per_account_per_minute"`
	MaxActiveKeysPerAccount   int    `yaml:"max_active_keys_per_account"`
	MaxLivePerSubnet          int    `yaml:"max_live_per_subnet"`
}

// AppAttestGuestDefaults is the guest chat block with every switch off
// and the SPEC-006-R046 default limits.
func AppAttestGuestDefaults() AppAttestGuestConfig {
	return AppAttestGuestConfig{
		Model:                    "deepseek-v4.1-flash-1214-uncensored-tee",
		PerDeviceDailyMessages:   10,
		GlobalDailyMessages:      2000,
		NewDeviceSharePercent:    25,
		GlobalDailyNewDevices:    500,
		NewDevicesPerIPPerDay:    3,
		MintsPerDevicePerDay:     5,
		MaxGiveBacksPerDevice:    5,
		FreeMaxOutputTokens:      16384,
		FreeMaxRequestBytes:      65536,
		FreeMaxInFlight:          8,
		FreeMaxSeconds:           300,
		GuestKeyTTLMinutes:       1440,
		ChallengePerIPPerMinute:  30,
		MintPerIPPerMinute:       10,
		ChallengeGlobalPerMinute: 600,
		MintGlobalPerMinute:      300,
	}
}

// PublishPublicModelIDs reports whether GET /v1/models emits clean canonical
// public model IDs (#117) as `id` with the previous `id` moved to `aliases[0]`.
// Enabled by default; set features.public_model_ids_enabled: false to restore
// legacy /v1/models IDs.
func (f FeaturesConfig) PublishPublicModelIDs() bool {
	return f.PublicModelIDsEnabled == nil || *f.PublicModelIDsEnabled
}

// InstantSignupConfig configures SPEC-006-R031 POST /v1/signup/instant, the
// browserless agent signup. Enabled by default. DefaultModel, when set, is
// returned to the agent as the model to configure; empty omits the field.
type InstantSignupConfig struct {
	Enabled      bool   `yaml:"enabled"`
	DefaultModel string `yaml:"default_model"`
	ConsoleURL   string `yaml:"console_url"`
}

// EHBPConfig configures End-to-End Encrypted Inference via EHBP (HPKE HTTP Body Encryption).
type EHBPConfig struct {
	Enabled         bool   `yaml:"enabled"`
	DefaultModel    string `yaml:"default_model"`
	MaxRequestBytes int64  `yaml:"max_request_bytes"`
	// TEESealedOnly (malibu-core#18, default off) serves a -tee or
	// TEE-routed model only sealed to its TEE route: plaintext requests are
	// refused with ehbp_required, and sealed requests or key discovery for a
	// -tee name with no TEE route get tee_route_unavailable instead of the
	// coordinator. Turned on in the measured TEE CVM template at cutover.
	TEESealedOnly bool `yaml:"tee_sealed_only"`
}

// TrustedPoolsConfig is the SPEC-042 Layer 2 gateway feature. Default-off.
// AccountPools binds a static authorized-pool ceiling to a buyer credential at
// account granularity (a key belongs to exactly one account, so this is a
// safe superset-free binding until per-key pool scopes land). A request may
// select only a pool present in its account's static list unless
// CoordinatorAuthorizes is enabled. CoordinatorAuthorizes is the explicit
// SPEC-043 creator self-service mode where the gateway refreshes the
// coordinator's service-token-protected buyer authorization projection,
// evaluates that map locally, and the coordinator still enforces durable buyer
// authorization at dispatch.
type TrustedPoolsConfig struct {
	Enabled               bool                `yaml:"enabled"`
	CoordinatorAuthorizes bool                `yaml:"coordinator_authorizes"`
	AccountPools          map[string][]string `yaml:"account_pools"`
	// RejectionTimingFloorMS is the SPEC-043-R007 active minimum for every
	// pool-selection rejection path (unknown/unauthorized/disabled/unavailable).
	// Zero means the normative 50 ms floor. Positive values below 50 are
	// rejected at config validation even when trusted pools are disabled,
	// because a named selector while disabled is itself an R007 rejection class.
	RejectionTimingFloorMS int `yaml:"rejection_timing_floor_ms"`
}

// RejectionTimingFloor returns the active pool-rejection timing floor.
// Unconfigured (0) defaults to 50 ms so fail-closed oracle protection remains
// on even when operators omit the YAML key. Positive sub-50 values are clamped
// to 50 ms as defense in depth if validation is bypassed.
func (t TrustedPoolsConfig) RejectionTimingFloor() time.Duration {
	ms := t.RejectionTimingFloorMS
	if ms <= 0 {
		ms = 50
	} else if ms < 50 {
		ms = 50
	}
	return time.Duration(ms) * time.Millisecond
}

// Authorizes reports whether static account_pools config allows accountID to
// select poolID. Fail-closed: empty inputs and accounts absent from
// account_pools authorize nothing. This is a pure map lookup with no
// coordinator interaction, so static mode runs before any capability roundtrip
// and cannot become an existence oracle (SPEC-042-R010).
func (t TrustedPoolsConfig) Authorizes(accountID, poolID string) bool {
	if accountID == "" || poolID == "" {
		return false
	}
	for _, p := range t.AccountPools[accountID] {
		if p == poolID {
			return true
		}
	}
	return false
}

type RelayBlindRequestsConfig struct {
	Enabled                    bool     `yaml:"enabled"`
	ReplayRetentionSeconds     int      `yaml:"replay_retention_seconds"`
	TimestampMaxSkewSeconds    int      `yaml:"timestamp_max_skew_seconds"`
	RouteReservationTTLSeconds int      `yaml:"route_reservation_ttl_seconds"`
	MaxEncryptedRequestBytes   int64    `yaml:"max_encrypted_request_bytes"`
	MetadataRequestsPerMinute  int      `yaml:"metadata_requests_per_minute"`
	ReplayMaxRowsPerAccount    int      `yaml:"replay_max_rows_per_account"`
	ReplayMaxBytesPerAccount   int64    `yaml:"replay_max_bytes_per_account"`
	Algorithms                 []string `yaml:"algorithms"`
}

func Default() Config {
	return Config{
		Listen: ListenConfig{BindAddress: "127.0.0.1", Port: 9443},
		Proxy:  ProxyConfig{TrustedCIDRs: []string{"127.0.0.0/8", "::1/128"}},
		Public: PublicConfig{BaseURL: "https://api.malibu.tech"},
		Coordinator: CoordinatorConfig{
			BuyerURL: "http://127.0.0.1:8443", OperatorURL: "http://127.0.0.1:8444", PoolzPollInterval: 10,
		},
		Storage: StorageConfig{Driver: "sqlite", DBPath: "gateway.db", DemandRetentionHours: 24, BackgroundWALCheckpoint: true, SlowStepWarnMS: DefaultSlowStepWarnMS, Retention: StorageRetentionConfig{
			ConcurrencyReservations: "off",
			UsageEvents:             "off",
			IntervalMinutes:         60,
			BatchSize:               250,
			BatchPauseMillis:        250,
			MaxRowsPerPass:          100_000,
		}},
		Auth: AuthConfig{
			KeyPrefix:           "mp_",
			KeyHash:             "hmac_sha256",
			GitHubOAuthEnabled:  true,
			GoogleOAuthEnabled:  false,
			AppleAuthEnabled:    false,
			EmailOTPAuthEnabled: false,
			Apple: AppleAuthConfig{
				JWKSURL: "https://appleid.apple.com/auth/keys",
				Issuer:  "https://appleid.apple.com",
			},
			OAuth: OAuthConfig{StateMaxPerIP: 20, CallbackAllowlist: []string{
				"https://api.malibu.tech/auth/github/callback",
			}, GitHub: GitHubOAuthConfig{
				AuthorizeURL: "https://github.com/login/oauth/authorize",
				TokenURL:     "https://github.com/login/oauth/access_token",
				UserURL:      "https://api.github.com/user",
				EmailsURL:    "https://api.github.com/user/emails",
			}, Google: GoogleOAuthConfig{
				AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth",
				TokenURL:     "https://oauth2.googleapis.com/token",
				UserInfoURL:  "https://openidconnect.googleapis.com/v1/userinfo",
			}},
			WalletSessions: WalletSessionsConfig{
				Enabled:                          false,
				BearerPrefix:                     "mps_",
				MaxSessionTTLSeconds:             3600,
				MaxChallengeTTLSeconds:           300,
				MaxTotalTokenCap:                 100000,
				MaxPerRequestTokenCap:            4096,
				MaxActiveSessionsPerAccount:      100,
				MaxActiveSessionsPerWallet:       20,
				ChallengeIssuancePerIPPerHour:    60,
				SessionIssuancePerAccountPerHour: 60,
				ChallengeBodyBytes:               16 * 1024,
				RegistrationBodyBytes:            16 * 1024,
				SignatureMaxAgeSeconds:           300,
				SignatureMaxFutureSkewSeconds:    30,
				MetadataRequestsPerMinute:        120,
				ReplayMaxRowsPerSession:          10000,
				ReplayMaxBytesPerSession:         4 * 1024 * 1024,
			},
		},
		Quotas: QuotasConfig{
			AccountDailyTokens:       1_000_000,
			DemoDailyTokensPerIP:     1000,
			DemoSessionsPerIPPerHour: 10,
			// Issue #375: AccountConcurrency=4 gives one runaway
			// buyer enough headroom for normal multi-agent fan-out
			// without letting a large local burst monopolize the
			// provider pool. AccountRequestRatePerSecond is the
			// gateway-edge steady request-start bucket for the same
			// account_id.
			// DemoConcurrency stays at 2 because M1-8 / PERF-6
			// documented that 3+ parallel demo requests from one
			// IP saturate the MLX-serialized provider pool for up
			// to CoordinatorTimeout — an accidental DoS against
			// paying buyers. Bumping the demo default to 3 would
			// re-introduce that regression. Operators can override
			// account_concurrency, wholesale_account_concurrency,
			// account_request_rate_per_second, or demo_concurrency
			// in gateway.yaml.
			AccountConcurrency:                  4,
			WholesaleAccountConcurrency:         0,
			AccountRequestRatePerSecond:         30,
			DemoConcurrency:                     2,
			SignupAccountsPerIPPerDay:           3,
			GitHubSignupAccountsPerIPPerDay:     20,
			GitHubSignupAccountsPerSubnetPerDay: 40,
			GitHubSignupGlobalPerDay:            2000,
			GoogleSignupAccountsPerIPPerDay:     20,
			GoogleSignupAccountsPerSubnetPerDay: 40,
			GoogleSignupGlobalPerDay:            2000,
			AppleSignupAccountsPerIPPerDay:      20,
			AppleSignupAccountsPerSubnetPerDay:  40,
			AppleSignupGlobalPerDay:             2000,
			EmailSignupAccountsPerIPPerDay:      10,
			EmailSignupAccountsPerSubnetPerDay:  25,
			EmailSignupGlobalPerDay:             1000,
			WalletSignupAccountsPerIPPerDay:     10,
			WalletSignupAccountsPerSubnetPerDay: 40,
			WalletSignupGlobalPerDay:            1000,
			InstantSignupPerSubnetPerDay:        10,
			InstantSignupPerEmailPerDay:         3,
			InstantSignupGlobalPerDay:           1000,
			InstantSignupConcurrency:            2,
			InstantSignupRequestRatePerSecond:   2,
			FreeAccountConcurrency:              2,
			ReaperIntervalHours:                 1,
			ReservationMaxAgeHours:              24,
			StaleSettlementHoldGraceHours:       24,
			// #762: 60s covers the SDK/OpenRouter retry ladder (which
			// re-sends within seconds) without turning the gateway into a
			// general response cache. Longer windows widen the only real
			// false-positive: a deliberate re-roll at temperature > 0.
			IdlessDedupeWindowSeconds: 60,
			WalletFreeTier: WalletFreeTierConfig{
				MinDepositUSD:                1.0,
				MinEthMainnetNonce:           1,
				MinEthBalanceWei:             "2000000000000000",
				MinUSDCBalanceMicros:         5_000_000,
				MinSolLamports:               50_000_000,
				BaseLookbackBlocks:           43200,
				OnChainTimeoutMS:             2500,
				OnChainGrantsPerIPPerDay:     2,
				OnChainGrantsPerSubnetPerDay: 5,
				OnChainGrantsGlobalPerDay:    200,
			},
		},
		Limits: LimitsConfig{
			MaxTokensPerRequest:          32768,
			DemoMaxTokensPerRequest:      512,
			MaxFeedbackCommentBytes:      2000,
			MaxFeedbackBodyBytes:         16 * 1024,
			FeedbackRequestsPerIPPerHour: 10,
			RequestBodyBytes:             32 << 20,
			InflightRequestBodyBytes:     192 << 20,
		},
		Capacity: CapacityConfig{
			MonthlyBudgetUSD: 500, ReadyProviderDegradedThreshold: 1, ProjectedCostTier1Percent: 80, TierCooldownSeconds: 3600,
		},
		Timeouts: TimeoutsConfig{
			CoordinatorRequestSeconds:       300,
			CoordinatorHeaderTimeoutSeconds: 300,
			// #760 defaults. Connect 60s (NOT 15s) so a provider warmup
			// window behind a cold coordinator does not 503 the buyer.
			// Admission 120s fails a pre-header hang ~2.5x faster than the
			// old 300s wall. First token 120s covers a slow prefill.
			// Ceiling 60s + 250ms/token, capped at 3600s and floored at
			// coordinator_request_seconds so it is never shorter than the
			// flat wall it replaces. 3600s covers a full 32k-token reasoning
			// answer on a slow serial provider (~15-25 tok/s plus a
			// multi-minute prefill); 900s cut those mid-answer.
			CoordinatorConnectSeconds:   60,
			CoordinatorAdmissionSeconds: 120,
			FirstTokenSeconds:           0, // derive min(120, header timeout)
			StreamCeilingFloorSeconds:   60,
			StreamCeilingPerTokenMS:     250,
			StreamCeilingMaxSeconds:     3600,
			FreeStreamMaxSeconds:        180,
			NonStreamRequestSeconds:     0, // inherit coordinator_request_seconds
			StreamingIdleMS:             10000,
			// One full served-context prefill on a shared provider (#2192).
			DecodeIdleSharedPrefillMaxMS: 60000,

			// Conservative: DeepSeek-V4 prefills ~280 tok/s on a Studio.
			FirstTokenPrefillTokensPerSecond: 100,
		},
		Settlement: SettlementConfig{
			ReconcileEnabled:               true,
			ReconcileIntervalSeconds:       30,
			ReconcileBatchLimit:            100,
			ReconcileRequestTimeoutSeconds: 10,
			// #763. journal_enabled must DEFAULT to true because Validate
			// requires it: a pre-#763 gateway.yaml sets no journal keys, and
			// a false default would refuse to boot every existing config.
			JournalEnabled:                 true,
			JournalDir:                     "", // derive from storage.db_path
			JournalFsync:                   true,
			JournalSegmentMaxBytes:         16 << 20,
			JournalMaxTotalBytes:           512 << 20,
			JournalRetentionHours:          1,
			JournalRecoveryIntervalSeconds: 30,
			JournalRecoveryBatchLimit:      100,
			JournalRecoveryGraceSeconds:    60,
		},
		CORS:     CORSConfig{AllowedOrigins: []string{"https://console.malibu.tech", "https://malibu.tech"}},
		Routing:  RoutingConfig{StickyEnabled: false, StickyTTLS: 1800},
		Retry503: Retry503Config{Enabled: true, RetryNoProviderAvailable: false, MaxAttempts: 3, BackoffBaseMs: 100, BackoffMaxMs: 500},
		Explorer: ExplorerConfig{Enabled: false},
		Features: FeaturesConfig{ResponsesAPIEnabled: true, AnthropicMessagesEnabled: true, RelayBlindRequests: RelayBlindRequestsConfig{
			Enabled:                    true,
			ReplayRetentionSeconds:     600,
			TimestampMaxSkewSeconds:    60,
			RouteReservationTTLSeconds: 30,
			MaxEncryptedRequestBytes:   1048576,
			MetadataRequestsPerMinute:  120,
			ReplayMaxRowsPerAccount:    10000,
			ReplayMaxBytesPerAccount:   4 * 1024 * 1024,
			Algorithms:                 []string{"x25519-hkdf-sha256-a256gcm-v1"},
		}, PrivacyClass: PrivacyClassConfig{Enabled: true}, EHBP: EHBPConfig{
			Enabled:         true,
			MaxRequestBytes: 4 << 20,
		}, InstantSignup: InstantSignupConfig{
			Enabled:    true,
			ConsoleURL: "https://malibu.tech/console",
		}, DeviceAuth: DeviceAuthConfig{
			Enabled:                   false,
			VerificationURI:           "https://malibu.tech/console/connect",
			MaxLive:                   5000,
			StartPerIPPerMinute:       10,
			StartPerSubnetPerMinute:   30,
			PollPerIPPerMinute:        60,
			DecidePerAccountPerMinute: 30,
			MaxActiveKeysPerAccount:   25,
			MaxLivePerSubnet:          20,
		}, AppAttestGuest: AppAttestGuestDefaults()},
		Notifications: DefaultNotificationsConfig(),
		Support:       DefaultSupportConfig(),
		RouterBackend: RouterBackendConfig{
			Enabled:                 false,
			TimeoutSeconds:          120,
			MaxConcurrency:          16,
			PerModelConcurrency:     8,
			BreakerFailureThreshold: 5,
			BreakerCooldownSeconds:  30,
			OfflineAdmit:            RouterBackendOfflineAdmitDefaults(),
		},
		RuntimePolicy: RuntimePolicyConfig{
			Enabled:             false,
			PollIntervalSeconds: DefaultRuntimePolicyPollSeconds,
		},
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return Config{}, err
	}
	var strictRB struct {
		RouterBackend yaml.Node `yaml:"router_backend"`
	}
	if err := yaml.Unmarshal(b, &strictRB); err != nil {
		return Config{}, err
	}
	if strictRB.RouterBackend.Kind != 0 {
		rbBytes, err := yaml.Marshal(&strictRB.RouterBackend)
		if err != nil {
			return Config{}, err
		}
		dec := yaml.NewDecoder(bytes.NewReader(rbBytes))
		dec.KnownFields(true)
		var decoded RouterBackendConfig
		if err := dec.Decode(&decoded); err != nil && !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("router_backend: %w", err)
		}
	}
	var explicit struct {
		Features struct {
			PrivacyClass struct {
				Enabled *bool `yaml:"enabled"`
			} `yaml:"privacy_class"`
			RelayBlindRequests struct {
				MaxEncryptedRequestBytes *int64 `yaml:"max_encrypted_request_bytes"`
			} `yaml:"relay_blind_requests"`
		} `yaml:"features"`
	}
	if err := yaml.Unmarshal(b, &explicit); err == nil {
		if !cfg.Features.RelayBlindRequests.Enabled && explicit.Features.PrivacyClass.Enabled == nil {
			cfg.Features.PrivacyClass.Enabled = false
		}
		if explicit.Features.RelayBlindRequests.MaxEncryptedRequestBytes == nil &&
			cfg.Limits.RequestBodyBytes > 0 &&
			cfg.Features.RelayBlindRequests.MaxEncryptedRequestBytes > cfg.Limits.RequestBodyBytes {
			cfg.Features.RelayBlindRequests.MaxEncryptedRequestBytes = cfg.Limits.RequestBodyBytes
		}
	}
	if err := cfg.resolveEnv(); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadStoragePath reads only what -import-db needs from the config at path:
// storage.db_path, with the same defaults (Default) and the same storage
// checks as Validate (driver sqlite, db_path set). It does not resolve env:
// references and does not validate any other field, so the import step
// needs none of the gateway's secrets. Gateway startup keeps using Load.
func LoadStoragePath(path string) (string, error) {
	cfg := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var doc struct {
		Storage *StorageConfig `yaml:"storage"`
	}
	doc.Storage = &cfg.Storage
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return "", err
	}
	if cfg.Storage.Driver != "sqlite" {
		return "", fmt.Errorf("storage.driver must be sqlite for v1")
	}
	if cfg.Storage.DBPath == "" {
		return "", fmt.Errorf("storage.db_path must be set")
	}
	return cfg.Storage.DBPath, nil
}

// resolveEnv expands "env:NAME" sentinels in secret-bearing fields by
// reading the named environment variable. This is intentionally
// duplicated from the coordinator-side resolver at
// coordinator/internal/config/config.go:410-422 to avoid a
// cross-module import; the M3-2 audit recorded that as the house
// pattern for config plumbing.
//
// FAIL-CLOSED contract (codex PR #73 MED fix): when the YAML uses an
// env: sentinel and the referenced variable is unset OR empty, Load
// returns an error. Pre-fix, the silent fall-through to "" let the
// gateway boot with an empty ServiceToken — at which point
// UpstreamCoordinatorBearer() silently fell back to OperatorKey,
// defeating the M3-2 cutover the operator had configured. Matches the
// coordinator-side fail-closed pattern.
func (c *Config) resolveEnv() error {
	for _, f := range []struct {
		field string
		dst   *string
	}{
		{"coordinator.operator_key", &c.Coordinator.OperatorKey},
		{"coordinator.service_token", &c.Coordinator.ServiceToken},
		{"coordinator.client_cert_pem", &c.Coordinator.ClientCertPEM},
		{"coordinator.client_key_pem", &c.Coordinator.ClientKeyPEM},
		{"features.app_attest_guest.app_ids", &c.Features.AppAttestGuest.AppIDs},
		{"auth.key_hash_secret", &c.Auth.KeyHashSecret},
		{"auth.oauth.github.client_id", &c.Auth.OAuth.GitHub.ClientID},
		{"auth.oauth.github.client_secret", &c.Auth.OAuth.GitHub.ClientSecret},
		{"auth.demo.signing_secret", &c.Auth.Demo.SigningSecret},
		{"auth.wallet_sessions.wallet_fingerprint_secret", &c.Auth.WalletSessions.WalletFingerprintSecret},
		{"router_backend.api_key", &c.RouterBackend.APIKey},
		{"router_backend.relay_api_key", &c.RouterBackend.RelayAPIKey},
		{"router_backend.cache_key_secret", &c.RouterBackend.CacheKeySecret},
	} {
		v, err := resolveEnvValue(f.field, *f.dst)
		if err != nil {
			return err
		}
		*f.dst = v
	}
	if v, err := resolveOptionalEnvValue("coordinator.payout_token", c.Coordinator.PayoutToken); err != nil {
		return err
	} else {
		c.Coordinator.PayoutToken = v
	}
	if c.Auth.GoogleOAuthEnabled {
		for _, f := range []struct {
			field string
			dst   *string
		}{
			{"auth.oauth.google.client_id", &c.Auth.OAuth.Google.ClientID},
			{"auth.oauth.google.client_secret", &c.Auth.OAuth.Google.ClientSecret},
		} {
			v, err := resolveEnvValue(f.field, *f.dst)
			if err != nil {
				return err
			}
			*f.dst = v
		}
	}
	if err := c.Notifications.resolveEnv(); err != nil {
		return err
	}
	if err := c.Support.resolveEnv(); err != nil {
		return err
	}
	if err := c.Admin.resolveEnv(); err != nil {
		return err
	}
	if err := c.SellerMarketplace.resolveEnv(); err != nil {
		return err
	}
	for keyID, value := range c.Auth.WalletSessions.BearerHashKeys {
		resolved, err := resolveEnvValue("auth.wallet_sessions.bearer_hash_keys."+keyID, value)
		if err != nil {
			return err
		}
		c.Auth.WalletSessions.BearerHashKeys[keyID] = resolved
	}
	for i := range c.RouterBackend.Models {
		if strings.TrimSpace(c.RouterBackend.Models[i].APIKey) != "" {
			resolved, err := resolveEnvValue(fmt.Sprintf("router_backend.models[%d].api_key", i), c.RouterBackend.Models[i].APIKey)
			if err != nil {
				return err
			}
			c.RouterBackend.Models[i].APIKey = resolved
		}
		if strings.TrimSpace(c.RouterBackend.Models[i].EHBPInboundToken) != "" {
			resolved, err := resolveEnvValue(fmt.Sprintf("router_backend.models[%d].ehbp_inbound_token", i), c.RouterBackend.Models[i].EHBPInboundToken)
			if err != nil {
				return err
			}
			c.RouterBackend.Models[i].EHBPInboundToken = resolved
		}
		for j := range c.RouterBackend.Models[i].Upstreams {
			if strings.TrimSpace(c.RouterBackend.Models[i].Upstreams[j].APIKey) == "" {
				continue
			}
			resolved, err := resolveEnvValue(fmt.Sprintf("router_backend.models[%d].upstreams[%d].api_key", i, j), c.RouterBackend.Models[i].Upstreams[j].APIKey)
			if err != nil {
				return err
			}
			c.RouterBackend.Models[i].Upstreams[j].APIKey = resolved
		}
	}
	for i := range c.RouterBackend.ImageModels {
		if strings.TrimSpace(c.RouterBackend.ImageModels[i].APIKey) == "" {
			continue
		}
		resolved, err := resolveEnvValue(fmt.Sprintf("router_backend.image_models[%d].api_key", i), c.RouterBackend.ImageModels[i].APIKey)
		if err != nil {
			return err
		}
		c.RouterBackend.ImageModels[i].APIKey = resolved
	}
	for i := range c.RouterBackend.VideoModels {
		if strings.TrimSpace(c.RouterBackend.VideoModels[i].APIKey) == "" {
			continue
		}
		resolved, err := resolveEnvValue(fmt.Sprintf("router_backend.video_models[%d].api_key", i), c.RouterBackend.VideoModels[i].APIKey)
		if err != nil {
			return err
		}
		c.RouterBackend.VideoModels[i].APIKey = resolved
	}
	if err := c.RouterBackend.resolveVideoRelayEnv(); err != nil {
		return err
	}
	for i := range c.RouterBackend.AudioModels {
		for j := range c.RouterBackend.AudioModels[i].Upstreams {
			u := &c.RouterBackend.AudioModels[i].Upstreams[j]
			resolved, err := resolveEnvValue(fmt.Sprintf("router_backend.audio_models[%d].upstreams[%d].api_key", i, j), u.APIKey)
			if err != nil {
				return err
			}
			u.APIKey = resolved
		}
	}
	for i := range c.RouterBackend.Discovery.Sources {
		if strings.TrimSpace(c.RouterBackend.Discovery.Sources[i].APIKey) == "" {
			continue
		}
		resolved, err := resolveEnvValue(fmt.Sprintf("router_backend.discovery.sources[%d].api_key", i), c.RouterBackend.Discovery.Sources[i].APIKey)
		if err != nil {
			return err
		}
		c.RouterBackend.Discovery.Sources[i].APIKey = resolved
	}
	return nil
}

// resolveOptionalEnvValue resolves an env: reference like resolveEnvValue,
// except that a variable that is set to the empty string resolves to "" (not
// configured). An unset variable is still an error, so a misspelt name fails
// the load instead of silently disabling the setting.
func resolveOptionalEnvValue(field, v string) (string, error) {
	if !strings.HasPrefix(v, "env:") {
		return v, nil
	}
	name := strings.TrimPrefix(v, "env:")
	resolved, ok := os.LookupEnv(name)
	if !ok {
		return "", fmt.Errorf("%s references env:%s but the environment variable is unset", field, name)
	}
	return resolved, nil
}

func resolveEnvValue(field, v string) (string, error) {
	if !strings.HasPrefix(v, "env:") {
		return v, nil
	}
	name := strings.TrimPrefix(v, "env:")
	resolved := os.Getenv(name)
	if resolved == "" {
		return "", fmt.Errorf("%s references env:%s but the environment variable is unset or empty", field, name)
	}
	return resolved, nil
}

func (c Config) Validate() error {
	if err := c.Notifications.validate(); err != nil {
		return err
	}
	if err := c.Support.validate(); err != nil {
		return err
	}
	if err := c.SellerMarketplace.validate(); err != nil {
		return err
	}
	if c.Listen.BindAddress == "" {
		return fmt.Errorf("listen.bind_address must be set")
	}
	if _, err := c.Coordinator.TLSClientConfig(); err != nil {
		return err
	}
	if c.Listen.Port <= 0 || c.Listen.Port > 65535 {
		return fmt.Errorf("listen.port must be between 1 and 65535")
	}
	if len(c.Proxy.TrustedCIDRs) == 0 {
		return fmt.Errorf("proxy.trusted_cidrs must contain at least one trusted proxy CIDR")
	}
	for i, cidr := range c.Proxy.TrustedCIDRs {
		if _, _, err := parseCIDROrIP(cidr); err != nil {
			return fmt.Errorf("proxy.trusted_cidrs[%d] must be a valid CIDR or IP: %w", i, err)
		}
	}
	if err := requireURL("public.base_url", c.Public.BaseURL); err != nil {
		return err
	}
	if c.Storage.Driver != "sqlite" {
		return fmt.Errorf("storage.driver must be sqlite for v1")
	}
	if c.Storage.DBPath == "" {
		return fmt.Errorf("storage.db_path must be set")
	}
	if c.Storage.DemandRetentionHours < 1 || c.Storage.DemandRetentionHours > 336 {
		return fmt.Errorf("storage.demand_retention_hours must be between 1 and 336")
	}
	if c.Storage.SlowStepWarnMS < 0 || c.Storage.SlowStepWarnMS > MaxSlowStepWarnMS {
		return fmt.Errorf("storage.slow_step_warn_ms must be between 0 and %d", MaxSlowStepWarnMS)
	}
	if err := c.Storage.Retention.validate(); err != nil {
		return err
	}
	if c.Coordinator.BuyerURL == "" {
		return fmt.Errorf("coordinator.buyer_url must be set")
	}
	if err := requireURL("coordinator.buyer_url", c.Coordinator.BuyerURL); err != nil {
		return err
	}
	if c.Coordinator.OperatorURL == "" {
		return fmt.Errorf("coordinator.operator_url must be set")
	}
	if err := requireURL("coordinator.operator_url", c.Coordinator.OperatorURL); err != nil {
		return err
	}
	if c.Coordinator.OperatorKey == "" {
		return fmt.Errorf("coordinator.operator_key must be set")
	}
	// After PR #87 item 3, service_token is
	// REQUIRED — the coordinator no longer accepts the legacy operator_key
	// fallback on /internal/*, so a gateway without service_token can't
	// route any buyer traffic.
	serviceToken := strings.TrimSpace(c.Coordinator.ServiceToken)
	if serviceToken == "" {
		return fmt.Errorf("coordinator.service_token must be set (post-M3-2 cutover: required for /internal/* upstream calls)")
	}
	// Compare after TrimSpace: the coordinator strips both sides before
	// matching the bearer, so "X" and "X " collapse to the same value
	// on the wire. A strict == on the raw fields would let an operator
	// pass distinctness while effectively reusing the operator credential.
	if serviceToken == strings.TrimSpace(c.Coordinator.OperatorKey) {
		return fmt.Errorf("coordinator.service_token must differ from coordinator.operator_key (rotation discipline: equal values — including whitespace-equivalent — would let the operator credential authenticate /internal/* by value)")
	}
	if err := c.Coordinator.validatePayoutToken(); err != nil {
		return err
	}
	if payoutToken := strings.TrimSpace(c.Coordinator.PayoutToken); payoutToken != "" {
		for _, other := range []struct{ name, value string }{
			{"support.agent_token", c.Support.AgentToken},
			{"support.approver_token", c.Support.ApproverToken},
			{"support.grant_token", c.Support.GrantToken},
			{"auth.key_hash_secret", c.Auth.KeyHashSecret},
		} {
			if payoutToken == strings.TrimSpace(other.value) {
				return fmt.Errorf("coordinator.payout_token must differ from %s", other.name)
			}
		}
	}
	if approverToken := strings.TrimSpace(c.Support.ApproverToken); approverToken != "" &&
		approverToken == strings.TrimSpace(c.Coordinator.OperatorKey) {
		return fmt.Errorf("support.approver_token must differ from coordinator.operator_key")
	}
	if grantToken := strings.TrimSpace(c.Support.GrantToken); grantToken != "" {
		for _, other := range []struct{ name, value string }{
			{"coordinator.operator_key", c.Coordinator.OperatorKey},
			{"coordinator.service_token", c.Coordinator.ServiceToken},
			{"coordinator.upstream_bearer", c.Coordinator.UpstreamCoordinatorBearer()},
			{"auth.key_hash_secret", c.Auth.KeyHashSecret},
		} {
			if grantToken == strings.TrimSpace(other.value) {
				return fmt.Errorf("support.grant_token must differ from %s", other.name)
			}
		}
	}
	if err := c.validateAdmin(); err != nil {
		return err
	}
	if c.Coordinator.PoolzPollInterval <= 0 {
		return fmt.Errorf("coordinator.poolz_poll_interval_s must be > 0")
	}
	if c.Auth.KeyPrefix != "mp_" {
		return fmt.Errorf("auth.key_prefix must be mp_")
	}
	if c.Auth.KeyHash != "hmac_sha256" && c.Auth.KeyHash != "sha256" {
		return fmt.Errorf("auth.key_hash must be hmac_sha256 or sha256")
	}
	if c.Auth.KeyHash == "hmac_sha256" && c.Auth.KeyHashSecret == "" {
		return fmt.Errorf("auth.key_hash_secret must be set when auth.key_hash is hmac_sha256")
	}
	if c.Routing.StickyEnabled && c.Auth.KeyHashSecret == "" {
		return fmt.Errorf("auth.key_hash_secret must be set when routing.sticky_enabled is true")
	}
	if c.Auth.Demo.SigningSecret == "" {
		return fmt.Errorf("auth.demo.signing_secret must be set")
	}
	if err := validateWholesaleAccountIDs(c.Auth.WholesaleAccountIDs); err != nil {
		return err
	}
	if err := c.RuntimePolicy.Validate(); err != nil {
		return err
	}
	if err := validateWalletSessionsConfig(c); err != nil {
		return err
	}
	if err := validateRelayBlindRequestsConfig(c); err != nil {
		return err
	}
	if err := validatePrivacyClassConfig(c); err != nil {
		return err
	}
	if err := validateTrustedPoolsConfig(c); err != nil {
		return err
	}
	if len(c.Auth.OAuth.CallbackAllowlist) == 0 {
		return fmt.Errorf("auth.oauth.callback_allowlist must not be empty")
	}
	for i, callback := range c.Auth.OAuth.CallbackAllowlist {
		if err := requireURL(fmt.Sprintf("auth.oauth.callback_allowlist[%d]", i), callback); err != nil {
			return err
		}
	}
	for i, returnTo := range c.Auth.OAuth.ReturnToAllowlist {
		if err := validateReturnToAllowlistEntry(fmt.Sprintf("auth.oauth.return_to_allowlist[%d]", i), returnTo); err != nil {
			return err
		}
	}
	if c.Auth.GitHubOAuthEnabled {
		if c.Auth.OAuth.GitHub.ClientID == "" || c.Auth.OAuth.GitHub.ClientSecret == "" {
			return fmt.Errorf("auth.oauth.github.client_id and client_secret must be set when GitHub OAuth is enabled")
		}
		if err := requireURL("auth.oauth.github.authorize_url", c.Auth.OAuth.GitHub.AuthorizeURL); err != nil {
			return err
		}
		if err := requireURL("auth.oauth.github.token_url", c.Auth.OAuth.GitHub.TokenURL); err != nil {
			return err
		}
		if err := requireURL("auth.oauth.github.user_url", c.Auth.OAuth.GitHub.UserURL); err != nil {
			return err
		}
		if err := requireHTTPSURL("auth.oauth.github.emails_url", c.Auth.OAuth.GitHub.EmailsURL); err != nil {
			return err
		}
	}
	if c.Auth.GoogleOAuthEnabled {
		if strings.TrimSpace(c.Auth.OAuth.Google.ClientID) == "" || strings.TrimSpace(c.Auth.OAuth.Google.ClientSecret) == "" {
			return fmt.Errorf("auth.oauth.google.client_id and client_secret must be set when Google OAuth is enabled")
		}
		if err := requireHTTPSURL("auth.oauth.google.authorize_url", c.Auth.OAuth.Google.AuthorizeURL); err != nil {
			return err
		}
		if err := requireHTTPSURL("auth.oauth.google.token_url", c.Auth.OAuth.Google.TokenURL); err != nil {
			return err
		}
		if err := requireHTTPSURL("auth.oauth.google.userinfo_url", c.Auth.OAuth.Google.UserInfoURL); err != nil {
			return err
		}
		hasGoogleCallback := false
		for _, cb := range c.Auth.OAuth.CallbackAllowlist {
			if u, err := url.Parse(cb); err == nil && u.Path == "/auth/google/callback" {
				hasGoogleCallback = true
				break
			}
		}
		if !hasGoogleCallback {
			return fmt.Errorf("auth.oauth.callback_allowlist must include a /auth/google/callback entry when Google OAuth is enabled")
		}
	}
	if c.Auth.AppleAuthEnabled {
		if len(c.Auth.Apple.AllowedAudiences) == 0 {
			return fmt.Errorf("auth.apple.allowed_audiences must not be empty when Apple auth is enabled")
		}
		for i, aud := range c.Auth.Apple.AllowedAudiences {
			if strings.TrimSpace(aud) == "" {
				return fmt.Errorf("auth.apple.allowed_audiences[%d] must not be empty", i)
			}
		}
		if err := requireHTTPSURL("auth.apple.jwks_url", c.Auth.Apple.JWKSURL); err != nil {
			return err
		}
		if jwksU, err := url.Parse(c.Auth.Apple.JWKSURL); err != nil || !strings.EqualFold(jwksU.Hostname(), "appleid.apple.com") {
			return fmt.Errorf("auth.apple.jwks_url host must be appleid.apple.com")
		}
		if strings.TrimSpace(c.Auth.Apple.Issuer) != "https://appleid.apple.com" {
			return fmt.Errorf("auth.apple.issuer must be https://appleid.apple.com")
		}
	}
	if c.Auth.EmailOTPAuthEnabled {
		if strings.TrimSpace(c.Auth.KeyHashSecret) == "" {
			return fmt.Errorf("auth.key_hash_secret must be set when email OTP auth is enabled")
		}
		if !c.Notifications.Enabled || strings.TrimSpace(c.Notifications.APIKey) == "" || strings.TrimSpace(c.Notifications.From) == "" {
			return fmt.Errorf("notifications.enabled, api_key, and from must be set when email OTP auth is enabled")
		}
	}
	if c.Auth.OAuth.StateMaxPerIP <= 0 {
		return fmt.Errorf("auth.oauth.state_max_per_ip must be > 0")
	}
	if c.Quotas.AccountDailyTokens <= 0 || c.Quotas.DemoDailyTokensPerIP <= 0 {
		return fmt.Errorf("quotas must be positive")
	}
	if c.Quotas.DemoSessionsPerIPPerHour <= 0 || c.Quotas.AccountConcurrency <= 0 || c.Quotas.SignupAccountsPerIPPerDay <= 0 {
		return fmt.Errorf("quota counters must be positive")
	}
	if c.Quotas.GitHubSignupAccountsPerIPPerDay <= 0 || c.Quotas.GitHubSignupAccountsPerSubnetPerDay <= 0 || c.Quotas.GitHubSignupGlobalPerDay <= 0 ||
		c.Quotas.GoogleSignupAccountsPerIPPerDay <= 0 || c.Quotas.GoogleSignupAccountsPerSubnetPerDay <= 0 || c.Quotas.GoogleSignupGlobalPerDay <= 0 ||
		c.Quotas.AppleSignupAccountsPerIPPerDay <= 0 || c.Quotas.AppleSignupAccountsPerSubnetPerDay <= 0 || c.Quotas.AppleSignupGlobalPerDay <= 0 ||
		c.Quotas.EmailSignupAccountsPerIPPerDay <= 0 || c.Quotas.EmailSignupAccountsPerSubnetPerDay <= 0 || c.Quotas.EmailSignupGlobalPerDay <= 0 ||
		c.Quotas.WalletSignupAccountsPerIPPerDay <= 0 || c.Quotas.WalletSignupAccountsPerSubnetPerDay <= 0 || c.Quotas.WalletSignupGlobalPerDay <= 0 {
		return fmt.Errorf("quotas.github_signup_*, quotas.google_signup_*, quotas.apple_signup_*, quotas.email_signup_* and quotas.wallet_signup_* must be positive")
	}
	if c.Quotas.AccountRequestRatePerSecond <= 0 {
		return fmt.Errorf("quotas.account_request_rate_per_second must be positive")
	}
	if c.Quotas.DemoConcurrency <= 0 {
		return fmt.Errorf("quotas.demo_concurrency must be positive")
	}
	if c.Quotas.InstantSignupPerSubnetPerDay <= 0 || c.Quotas.InstantSignupPerEmailPerDay <= 0 || c.Quotas.InstantSignupGlobalPerDay <= 0 ||
		c.Quotas.InstantSignupConcurrency <= 0 || c.Quotas.InstantSignupRequestRatePerSecond <= 0 {
		return fmt.Errorf("quotas.instant_signup_* must be positive")
	}
	if c.Quotas.FreeAccountConcurrency < 0 {
		return fmt.Errorf("quotas.free_account_concurrency must be >= 0")
	}
	if u := strings.TrimSpace(c.Features.InstantSignup.ConsoleURL); u != "" {
		parsed, err := url.Parse(u)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
			return fmt.Errorf("features.instant_signup.console_url must be an absolute https URL")
		}
	}
	if c.Quotas.WholesaleAccountConcurrency < 0 {
		return fmt.Errorf("quotas.wholesale_account_concurrency must be >= 0")
	}
	// The challenge HMAC and the per-address subject are subkeys of the
	// key-hash secret (SPEC-006-R046): without one the block cannot run.
	if c.Features.AppAttestGuest.Enabled && strings.TrimSpace(c.Auth.KeyHashSecret) == "" {
		return fmt.Errorf("auth.key_hash_secret must be set when features.app_attest_guest is enabled")
	}
	if err := c.Features.AppAttestGuest.validate(); err != nil {
		return err
	}
	if d := c.Features.DeviceAuth; d.Enabled {
		parsed, err := url.Parse(strings.TrimSpace(d.VerificationURI))
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("features.device_auth.verification_uri must be an absolute https URL without query or fragment")
		}
		if d.MaxLive <= 0 || d.StartPerIPPerMinute <= 0 || d.StartPerSubnetPerMinute <= 0 || d.PollPerIPPerMinute <= 0 || d.DecidePerAccountPerMinute <= 0 || d.MaxActiveKeysPerAccount <= 0 || d.MaxLivePerSubnet <= 0 {
			return fmt.Errorf("features.device_auth: max_live, max_live_per_subnet, max_active_keys_per_account and the per-minute limits must be > 0 when enabled")
		}
	}
	if c.Quotas.ReaperIntervalHours < 1 {
		return fmt.Errorf("quotas.reaper_interval_hours must be >= 1")
	}
	if c.Quotas.ReservationMaxAgeHours < 2 {
		return fmt.Errorf("quotas.reservation_max_age_hours must be >= 2")
	}
	if c.Quotas.StaleSettlementHoldGraceHours != 0 && c.Quotas.StaleSettlementHoldGraceHours < 24 {
		return fmt.Errorf("quotas.stale_settlement_hold_grace_hours must be 0 (disabled) or >= 24")
	}
	// 0 is legal (kill switch). The upper bound keeps a typo from turning the
	// bounded retry-dedupe index into a long-lived response cache.
	if c.Quotas.IdlessDedupeWindowSeconds > 3600 {
		return fmt.Errorf("quotas.idless_dedupe_window_seconds must be <= 3600")
	}
	wft := c.Quotas.WalletFreeTier
	maxDepositUSD := float64(math.MaxInt64 / 1_000_000)
	if math.IsNaN(wft.MinDepositUSD) || math.IsInf(wft.MinDepositUSD, 0) || wft.MinDepositUSD < 0 || wft.MinDepositUSD > maxDepositUSD {
		return fmt.Errorf("quotas.wallet_free_tier.min_deposit_usd must be a finite number between 0 and %d", math.MaxInt64/1_000_000)
	}
	isLoopbackHost := func(host string) bool {
		if strings.EqualFold(host, "localhost") {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
	for _, rpc := range []struct {
		name, raw string
	}{
		{"eth_mainnet_rpc_url", wft.EthMainnetRPCURL},
		{"base_rpc_url", wft.BaseRPCURL},
		{"solana_rpc_url", wft.SolanaRPCURL},
	} {
		trimmed := strings.TrimSpace(rpc.raw)
		if trimmed != "" {
			if err := requireURL("quotas.wallet_free_tier."+rpc.name, trimmed); err != nil {
				return err
			}
			u, _ := url.Parse(trimmed)
			if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
				return fmt.Errorf("quotas.wallet_free_tier.%s must use https scheme", rpc.name)
			}
		}
	}
	if wei := strings.TrimSpace(wft.MinEthBalanceWei); wei != "" {
		parsed, ok := new(big.Int).SetString(wei, 10)
		if !ok || parsed.Sign() < 0 {
			return fmt.Errorf("quotas.wallet_free_tier.min_eth_balance_wei must be a non-negative integer")
		}
	}
	if wft.OnChainTimeoutMS < 0 || wft.OnChainTimeoutMS > 10000 {
		return fmt.Errorf("quotas.wallet_free_tier.onchain_timeout_ms must be in 0..10000")
	}
	if wft.OnChainGrantsPerIPPerDay < 0 || wft.OnChainGrantsPerSubnetPerDay < 0 || wft.OnChainGrantsGlobalPerDay < 0 {
		return fmt.Errorf("quotas.wallet_free_tier.onchain_grants_* must be >= 0")
	}
	if c.Limits.MaxTokensPerRequest <= 0 || c.Limits.DemoMaxTokensPerRequest <= 0 || c.Limits.RequestBodyBytes <= 0 {
		return fmt.Errorf("limits must be positive")
	}
	if c.Limits.InflightRequestBodyBytes < c.Limits.RequestBodyBytes || c.Limits.InflightRequestBodyBytes > 16<<30 {
		return fmt.Errorf("limits.inflight_request_body_bytes must be between limits.request_body_bytes and 16 GiB")
	}
	modelOutputKeys := make(map[string]string, len(c.Limits.ModelMaxOutputTokens))
	for key, limit := range c.Limits.ModelMaxOutputTokens {
		normalized := NormalizeModelKey(key)
		if normalized == "" {
			return fmt.Errorf("limits.model_max_output_tokens keys must be non-empty model ids")
		}
		if limit <= 0 || limit > ModelMaxOutputTokensCeiling {
			return fmt.Errorf("limits.model_max_output_tokens[%q] must be in 1..%d", key, ModelMaxOutputTokensCeiling)
		}
		if prior, ok := modelOutputKeys[normalized]; ok {
			return fmt.Errorf("limits.model_max_output_tokens keys %q and %q name the same model", prior, key)
		}
		modelOutputKeys[normalized] = key
	}
	modelSharedKeys := make(map[string]string, len(c.Limits.ModelSharedConcurrency))
	for key, shared := range c.Limits.ModelSharedConcurrency {
		normalized := NormalizeModelKey(key)
		if normalized == "" {
			return fmt.Errorf("limits.model_shared_concurrency keys must be non-empty model ids")
		}
		if prior, ok := modelSharedKeys[normalized]; ok {
			return fmt.Errorf("limits.model_shared_concurrency keys %q and %q name the same model", prior, key)
		}
		modelSharedKeys[normalized] = key
		if shared.MaxInFlight <= 0 {
			return fmt.Errorf("limits.model_shared_concurrency[%q].max_in_flight must be positive", key)
		}
		if shared.LongPromptTokens < 0 || shared.LongPromptMaxInFlight < 0 {
			return fmt.Errorf("limits.model_shared_concurrency[%q].long_prompt_tokens and long_prompt_max_in_flight must be >= 0", key)
		}
		if (shared.LongPromptTokens > 0) != (shared.LongPromptMaxInFlight > 0) {
			return fmt.Errorf("limits.model_shared_concurrency[%q].long_prompt_tokens and long_prompt_max_in_flight must be set together", key)
		}
		if shared.LongPromptMaxInFlight > shared.MaxInFlight {
			return fmt.Errorf("limits.model_shared_concurrency[%q].long_prompt_max_in_flight must be <= max_in_flight", key)
		}
		if len(shared.ExemptAccountIDs) == 0 {
			return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids must not be empty", key)
		}
		for _, id := range shared.ExemptAccountIDs {
			if id == "" || id != strings.TrimSpace(id) {
				return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids must be account ids without surrounding spaces", key)
			}
		}
	}
	if c.Limits.MaxFeedbackCommentBytes <= 0 || c.Limits.MaxFeedbackBodyBytes <= 0 || c.Limits.FeedbackRequestsPerIPPerHour <= 0 {
		return fmt.Errorf("feedback limits must be positive")
	}
	if int64(c.Limits.MaxFeedbackCommentBytes) > c.Limits.MaxFeedbackBodyBytes {
		return fmt.Errorf("limits.max_feedback_comment_bytes must be <= limits.max_feedback_body_bytes")
	}
	if c.Capacity.MonthlyBudgetUSD <= 0 || c.Capacity.ReadyProviderDegradedThreshold <= 0 || c.Capacity.ProjectedCostTier1Percent <= 0 || c.Capacity.TierCooldownSeconds <= 0 {
		return fmt.Errorf("capacity thresholds must be positive")
	}
	if c.Timeouts.CoordinatorRequestSeconds <= 0 || c.Timeouts.CoordinatorHeaderTimeoutSeconds <= 0 || c.Timeouts.StreamingIdleMS <= 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	// Issue #760 per-phase deadline orderings.
	if c.Timeouts.CoordinatorConnectSeconds <= 0 || c.Timeouts.CoordinatorAdmissionSeconds <= 0 ||
		c.Timeouts.FirstTokenSeconds < 0 || c.Timeouts.StreamCeilingFloorSeconds <= 0 ||
		c.Timeouts.StreamCeilingPerTokenMS <= 0 || c.Timeouts.StreamCeilingMaxSeconds <= 0 ||
		c.Timeouts.NonStreamRequestSeconds < 0 || c.Timeouts.FirstTokenPrefillTokensPerSecond < 0 ||
		c.Timeouts.DecodeIdleSharedPrefillMaxMS < 0 {
		return fmt.Errorf("timeouts phase budgets must be positive")
	}
	if c.Timeouts.FreeStreamMaxSeconds < 0 {
		return fmt.Errorf("timeouts.free_stream_max_seconds must be >= 0")
	}
	if c.Timeouts.CoordinatorAdmissionSeconds < c.Timeouts.CoordinatorConnectSeconds {
		return fmt.Errorf("timeouts.coordinator_admission_seconds (%d) must be >= timeouts.coordinator_connect_seconds (%d) — admission spans the connect attempt plus the retry loop",
			c.Timeouts.CoordinatorAdmissionSeconds, c.Timeouts.CoordinatorConnectSeconds)
	}
	// Post-#92 / PR #167, retargeted after #760/#784: the transport header
	// timeout must cover every path that can legitimately defer coordinator
	// response headers. Streaming headers commit at the first commit-worthy
	// SSE event and are bounded by admission; non-streaming headers arrive only
	// after the buffered response completes and are bounded by the effective
	// non-streaming wall. The deploy gate at coordinator/dist/
	// check-deploy-config.sh (C2b) enforces this at deploy time; this runtime
	// check covers direct `gateway -config` / `gateway -check` starts outside
	// the deploy gate.
	effectiveNonStreamSeconds := c.Timeouts.CoordinatorRequestSeconds
	if c.Timeouts.NonStreamRequestSeconds > 0 {
		effectiveNonStreamSeconds = c.Timeouts.NonStreamRequestSeconds
	}
	requiredHeaderSeconds := c.Timeouts.CoordinatorAdmissionSeconds
	if effectiveNonStreamSeconds > requiredHeaderSeconds {
		requiredHeaderSeconds = effectiveNonStreamSeconds
	}
	if c.Timeouts.CoordinatorHeaderTimeoutSeconds < requiredHeaderSeconds {
		return fmt.Errorf("timeouts.coordinator_header_timeout_seconds (%d) must be >= max(timeouts.coordinator_admission_seconds (%d), effective timeouts.non_stream_request_seconds (%d)) — see SPEC-002 FR-P11a C2b",
			c.Timeouts.CoordinatorHeaderTimeoutSeconds, c.Timeouts.CoordinatorAdmissionSeconds, effectiveNonStreamSeconds)
	}
	// Twin of the C2b rule above, for the first-token phase: the transport
	// gives up on a header-less coordinator after coordinator_header_timeout_
	// seconds, so a first_token budget beyond that can never be observed —
	// streaming headers commit at the first commit-worthy SSE event (post-#92).
	// Only an EXPLICIT first_token budget can conflict with the transport
	// header timeout; the derived default (0) clamps itself to it. Admission
	// coverage is validated separately by the C2b relation above.
	if c.Timeouts.FirstTokenSeconds > 0 && c.Timeouts.CoordinatorHeaderTimeoutSeconds < c.Timeouts.FirstTokenSeconds {
		return fmt.Errorf("timeouts.coordinator_header_timeout_seconds (%d) must be >= timeouts.first_token_seconds (%d) — the transport header timeout bounds the first commit-worthy SSE event; set first_token_seconds to 0 to derive it",
			c.Timeouts.CoordinatorHeaderTimeoutSeconds, c.Timeouts.FirstTokenSeconds)
	}
	if c.Timeouts.StreamCeilingMaxSeconds < c.Timeouts.StreamCeilingFloorSeconds {
		return fmt.Errorf("timeouts.stream_ceiling_max_seconds (%d) must be >= timeouts.stream_ceiling_floor_seconds (%d)",
			c.Timeouts.StreamCeilingMaxSeconds, c.Timeouts.StreamCeilingFloorSeconds)
	}
	// Monotonicity invariant (#760): the derived streaming ceiling floors at
	// coordinator_request_seconds, so a max BELOW it would make the clamp
	// self-contradictory and hide a config that intended to SHORTEN the wall.
	if c.Timeouts.StreamCeilingMaxSeconds < c.Timeouts.CoordinatorRequestSeconds {
		return fmt.Errorf("timeouts.stream_ceiling_max_seconds (%d) must be >= timeouts.coordinator_request_seconds (%d) — the per-phase streaming ceiling must never be shorter than the flat wall it replaces",
			c.Timeouts.StreamCeilingMaxSeconds, c.Timeouts.CoordinatorRequestSeconds)
	}
	// A quota reservation must outlive the longest request it holds for, or
	// the reaper can expire it before the request settles. Both request
	// bounds are measured from gateway first byte; one extra minute covers
	// settlement after the bound fires.
	longestRequestSeconds := c.Timeouts.StreamCeilingMaxSeconds
	if effectiveNonStreamSeconds > longestRequestSeconds {
		longestRequestSeconds = effectiveNonStreamSeconds
	}
	if int64(c.Quotas.ReservationMaxAgeHours)*3600 < int64(longestRequestSeconds)+60 {
		return fmt.Errorf("quotas.reservation_max_age_hours (%d) must exceed the longest request bound (%ds, max of stream_ceiling_max_seconds and effective non_stream_request_seconds) by at least 60s",
			c.Quotas.ReservationMaxAgeHours, longestRequestSeconds)
	}
	if c.RouterBackend.Enabled {
		const routedHoldReaperSeconds = 3 * 3600
		longestRoutedSeconds := longestRequestSeconds
		if c.RouterBackend.TimeoutSeconds > longestRoutedSeconds {
			longestRoutedSeconds = c.RouterBackend.TimeoutSeconds
		}
		if int64(longestRoutedSeconds)+60 > routedHoldReaperSeconds {
			return fmt.Errorf("router_backend longest request bound (%ds, max of router_backend.timeout_s, timeouts.stream_ceiling_max_seconds, and effective non_stream_request_seconds) + 60s must not exceed coordinator routed hold reaper age (%ds)",
				longestRoutedSeconds, routedHoldReaperSeconds)
		}
	}
	if c.Timeouts.NonStreamRequestSeconds > 0 && c.Timeouts.NonStreamRequestSeconds < c.Timeouts.CoordinatorConnectSeconds {
		return fmt.Errorf("timeouts.non_stream_request_seconds (%d) must be >= timeouts.coordinator_connect_seconds (%d), or 0 to inherit coordinator_request_seconds",
			c.Timeouts.NonStreamRequestSeconds, c.Timeouts.CoordinatorConnectSeconds)
	}
	if !c.Settlement.ReconcileEnabled {
		return fmt.Errorf("settlement.reconcile_enabled must be true")
	}
	if c.Settlement.ReconcileIntervalSeconds <= 0 {
		return fmt.Errorf("settlement.reconcile_interval_s must be > 0 when settlement.reconcile_enabled is true")
	}
	if c.Settlement.ReconcileBatchLimit <= 0 || c.Settlement.ReconcileBatchLimit > 500 {
		return fmt.Errorf("settlement.reconcile_batch_limit must be between 1 and 500 when settlement.reconcile_enabled is true")
	}
	if c.Settlement.ReconcileRequestTimeoutSeconds <= 0 {
		return fmt.Errorf("settlement.reconcile_request_timeout_s must be > 0 when settlement.reconcile_enabled is true")
	}
	// #763 durable settlement journal. Mirrors the reconcile_enabled rule:
	// the money-path invariant it protects (a delivered request is always
	// billable) is not an operator posture.
	if !c.Settlement.JournalEnabled {
		return fmt.Errorf("settlement.journal_enabled must be true (issue #763: without the journal an after-commit settle failure permanently drops the bill)")
	}
	if !c.Settlement.JournalFsync {
		return fmt.Errorf("settlement.journal_fsync must be true (an unsynced journal survives a process crash but not a power loss)")
	}
	if c.Settlement.JournalSegmentMaxBytes <= 0 {
		return fmt.Errorf("settlement.journal_segment_max_bytes must be > 0")
	}
	if c.Settlement.JournalMaxTotalBytes < c.Settlement.JournalSegmentMaxBytes {
		return fmt.Errorf("settlement.journal_max_total_bytes (%d) must be >= settlement.journal_segment_max_bytes (%d)",
			c.Settlement.JournalMaxTotalBytes, c.Settlement.JournalSegmentMaxBytes)
	}
	if c.Settlement.JournalRetentionHours <= 0 {
		return fmt.Errorf("settlement.journal_retention_hours must be > 0")
	}
	if c.Settlement.JournalRecoveryIntervalSeconds <= 0 {
		return fmt.Errorf("settlement.journal_recovery_interval_s must be > 0")
	}
	if c.Settlement.JournalRecoveryBatchLimit <= 0 || c.Settlement.JournalRecoveryBatchLimit > 500 {
		return fmt.Errorf("settlement.journal_recovery_batch_limit must be between 1 and 500")
	}
	if c.Settlement.JournalRecoveryGraceSeconds < 0 {
		return fmt.Errorf("settlement.journal_recovery_grace_s must be >= 0")
	}
	if c.Routing.StickyTTLS <= 0 {
		return fmt.Errorf("routing.sticky_ttl_s must be > 0")
	}
	if c.Retry503.MaxAttempts < 1 || c.Retry503.MaxAttempts > 10 {
		return fmt.Errorf("retry_503.max_attempts must be between 1 and 10")
	}
	if c.Retry503.BackoffBaseMs < 10 || c.Retry503.BackoffBaseMs > 5000 {
		return fmt.Errorf("retry_503.backoff_base_ms must be between 10 and 5000")
	}
	if c.Retry503.BackoffMaxMs < 10 || c.Retry503.BackoffMaxMs > 10000 {
		return fmt.Errorf("retry_503.backoff_max_ms must be between 10 and 10000")
	}
	if c.Retry503.BackoffMaxMs < c.Retry503.BackoffBaseMs {
		return fmt.Errorf("retry_503.backoff_max_ms must be >= retry_503.backoff_base_ms")
	}
	corsOrigins := make(map[string]struct{}, len(c.CORS.AllowedOrigins))
	for i, origin := range c.CORS.AllowedOrigins {
		if origin == "*" || origin == "null" {
			return fmt.Errorf("cors.allowed_origins[%d] must not be wildcard or null", i)
		}
		u, err := url.Parse(origin)
		if err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("cors.allowed_origins[%d] must be an exact origin", i)
		}
		corsOrigins[strings.ToLower(u.Scheme)+"://"+strings.ToLower(u.Host)] = struct{}{}
	}
	// Every return_to allowlist entry must have a matching CORS origin,
	// otherwise the browser-side POST /auth/handoff/exchange call from the
	// return-to page's origin fails CORS after the OAuth redirect succeeds,
	// leaving the user on the return-to page with no API key and no
	// operator-visible signal beyond a browser console error.
	for i, returnTo := range c.Auth.OAuth.ReturnToAllowlist {
		u, err := url.Parse(returnTo)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue // validateReturnToAllowlistEntry above already covered this.
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			// Native app custom callback schemes do not make CORS browser calls.
			continue
		}
		origin := scheme + "://" + strings.ToLower(u.Host)
		if _, ok := corsOrigins[origin]; !ok {
			return fmt.Errorf("auth.oauth.return_to_allowlist[%d] origin %q missing matching cors.allowed_origins entry", i, origin)
		}
	}
	if err := validateRouterBackendConfig(c.RouterBackend, c.Auth.KeyHashSecret); err != nil {
		return err
	}
	return nil
}

func validateRouterBackendURL(rawURL, field string) error {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s must be an absolute URL", field)
	}
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(trimmed, "?#") {
		return fmt.Errorf("%s must not contain userinfo, query, or fragment", field)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	isLoopback := host == "127.0.0.1" || host == "localhost" || host == "::1"
	if scheme != "https" && !(scheme == "http" && isLoopback) {
		return fmt.Errorf("%s must use https:// for non-loopback hosts", field)
	}
	return nil
}

// RouterBackendOfflineAdmitDefaults is router_backend.offline_admit's default:
// off, $1 per account, 10% of the balance, 15-minute snapshots, 50 open
// holds per account, 50000 in all, prompt bound 128000 tokens without tiers,
// replay 2000 records per pass, 4 at a time, 50 per second.
func RouterBackendOfflineAdmitDefaults() RouterBackendOfflineAdmitConfig {
	return RouterBackendOfflineAdmitConfig{
		Enabled:                false,
		MaxCreditsPerAccount:   1_000_000,
		BalancePercent:         10,
		SnapshotMaxAgeSeconds:  900,
		MaxOpenHoldsPerAccount: 500,
		MaxOpenHoldsTotal:      50_000,
		MaxPromptTokensBound:   128_000,
		RecoveryBatchLimit:     2000,
		RecoveryConcurrency:    4,
		RecoveryMaxPerSecond:   50,
	}
}

func validateRouterBackendOfflineAdmit(oa RouterBackendOfflineAdmitConfig) error {
	if !oa.Enabled {
		return nil
	}
	if oa.MaxCreditsPerAccount < 1 || oa.MaxCreditsPerAccount > 1_000_000_000 {
		return fmt.Errorf("router_backend.offline_admit.max_credits_per_account must be in [1, 1000000000]")
	}
	if oa.BalancePercent < 1 || oa.BalancePercent > 100 {
		return fmt.Errorf("router_backend.offline_admit.balance_percent must be in [1, 100]")
	}
	if oa.SnapshotMaxAgeSeconds < 1 || oa.SnapshotMaxAgeSeconds > 86400 {
		return fmt.Errorf("router_backend.offline_admit.snapshot_max_age_seconds must be in [1, 86400]")
	}
	if oa.MaxOpenHoldsPerAccount < 1 || oa.MaxOpenHoldsPerAccount > 10_000 {
		return fmt.Errorf("router_backend.offline_admit.max_open_holds_per_account must be in [1, 10000]")
	}
	if oa.MaxOpenHoldsTotal < 1 || oa.MaxOpenHoldsTotal > 1_000_000 {
		return fmt.Errorf("router_backend.offline_admit.max_open_holds_total must be in [1, 1000000]")
	}
	if oa.MaxPromptTokensBound < 1 || oa.MaxPromptTokensBound > 10_000_000 {
		return fmt.Errorf("router_backend.offline_admit.max_prompt_tokens_bound must be in [1, 10000000]")
	}
	// 0 keeps the built-in default for the replay knobs (configs written
	// before they existed).
	if oa.RecoveryBatchLimit < 0 || oa.RecoveryBatchLimit > 100_000 {
		return fmt.Errorf("router_backend.offline_admit.recovery_batch_limit must be in [0, 100000]")
	}
	if oa.RecoveryConcurrency < 0 || oa.RecoveryConcurrency > 32 {
		return fmt.Errorf("router_backend.offline_admit.recovery_concurrency must be in [0, 32]")
	}
	if oa.RecoveryMaxPerSecond < 0 || oa.RecoveryMaxPerSecond > 1000 {
		return fmt.Errorf("router_backend.offline_admit.recovery_max_per_second must be in [0, 1000]")
	}
	return nil
}

func validateRouterBackendConfig(rb RouterBackendConfig, keyHashSecret string) error {
	if !rb.Enabled {
		return nil
	}
	if err := validateRouterBackendOfflineAdmit(rb.OfflineAdmit); err != nil {
		return err
	}
	if err := validateRouterBackendFreeAccess(rb.FreeAccess); err != nil {
		return err
	}
	if err := validateRouterBackendURL(rb.BaseURL, "router_backend.base_url"); err != nil {
		return err
	}
	if strings.TrimSpace(rb.RelayBaseURL) != "" {
		if err := validateRouterBackendURL(rb.RelayBaseURL, "router_backend.relay_base_url"); err != nil {
			return err
		}
		if pu, err := url.Parse(strings.TrimSpace(rb.RelayBaseURL)); err == nil {
			if (pu.Path != "" && pu.Path != "/") || pu.RawQuery != "" || pu.Fragment != "" || pu.User != nil {
				return fmt.Errorf("router_backend.relay_base_url must be a bare scheme://host origin without path, query, fragment, or userinfo")
			}
		}
	}
	if strings.TrimSpace(rb.APIKey) == "" {
		return fmt.Errorf("router_backend.api_key must be set when router_backend.enabled is true")
	}
	if strings.TrimSpace(rb.CacheKeySecret) == "" && strings.TrimSpace(keyHashSecret) == "" {
		return fmt.Errorf("router_backend.cache_key_secret or auth.key_hash_secret must be set when router_backend.enabled is true")
	}
	if rb.TimeoutSeconds <= 0 {
		return fmt.Errorf("router_backend.timeout_s must be > 0")
	}
	if rb.HeaderTimeoutSeconds < 0 {
		return fmt.Errorf("router_backend.header_timeout_s must be >= 0")
	}
	if rb.MaxConcurrency <= 0 || rb.PerModelConcurrency <= 0 {
		return fmt.Errorf("router_backend concurrency limits must be > 0")
	}
	if rb.SlotQueueMaxWaitMs < 0 || rb.SlotQueueMaxWaitMs > 30000 {
		return fmt.Errorf("router_backend.slot_queue_max_wait_ms must be in [0, 30000]")
	}
	if rb.SlotQueueMaxDepth < 0 || rb.SlotQueueMaxDepth > 512 {
		return fmt.Errorf("router_backend.slot_queue_max_depth must be in [0, 512]")
	}
	if rb.AutoRoutingTimeoutMs < 0 || rb.AutoRoutingTimeoutMs > 10000 {
		return fmt.Errorf("router_backend.auto_routing_timeout_ms must be in [0, 10000]")
	}
	if (rb.SlotQueueMaxWaitMs > 0) != (rb.SlotQueueMaxDepth > 0) {
		return fmt.Errorf("router_backend.slot_queue_max_wait_ms and slot_queue_max_depth must both be 0 (queue off) or both > 0")
	}
	if rb.BreakerFailureThreshold <= 0 || rb.BreakerCooldownSeconds <= 0 {
		return fmt.Errorf("router_backend breaker settings must be > 0")
	}
	if rb.RateLimitCooldownSeconds < 0 {
		return fmt.Errorf("router_backend.rate_limit_cooldown_s must be >= 0")
	}
	if rb.DefaultOmittedMaxOutputTokens < 0 || rb.DefaultOmittedMaxOutputTokens > ModelMaxOutputTokensCeiling {
		return fmt.Errorf("router_backend.default_omitted_max_output_tokens must be in [0, %d] (0 = default %d)", ModelMaxOutputTokensCeiling, DefaultRoutedOmittedMaxOutputTokens)
	}
	if rb.UnlimitedMaxInflight < 0 {
		return fmt.Errorf("router_backend.unlimited_max_inflight must be >= 0 (0 = no cap)")
	}
	if rb.UnlimitedPaceMaxWaitSeconds < 0 || rb.UnlimitedPaceMaxWaitSeconds > MaxUnlimitedPaceMaxWaitSeconds {
		return fmt.Errorf("router_backend.unlimited_pace_max_wait_s must be in [0, %d] (0 = default)", MaxUnlimitedPaceMaxWaitSeconds)
	}
	if rb.PassReplicaCount < 0 || rb.PassReplicaCount > 1000 {
		return fmt.Errorf("router_backend.pass_replica_count must be in [0, 1000]")
	}
	if err := validatePassAbuseScoringConfig(rb.PassAbuseScoring); err != nil {
		return err
	}
	if math.IsNaN(rb.AdaptiveHysteresisMargin) || math.IsInf(rb.AdaptiveHysteresisMargin, 0) || rb.AdaptiveHysteresisMargin < 0 || rb.AdaptiveHysteresisMargin >= 1 {
		return fmt.Errorf("router_backend.adaptive_hysteresis_margin must be in [0, 1)")
	}
	if rb.PreTokenBufferChunks < 0 || rb.PreTokenBufferBytes < 0 {
		return fmt.Errorf("router_backend pre-token buffer limits must be >= 0")
	}
	if rb.TTFTMinCutoffMs < 0 || rb.TTFTMaxCutoffMs < 0 {
		return fmt.Errorf("router_backend TTFT cutoffs must be >= 0")
	}
	if rb.TTFTMaxCutoffMs > 0 && rb.TTFTMinCutoffMs > rb.TTFTMaxCutoffMs {
		return fmt.Errorf("router_backend.ttft_min_cutoff_ms must be <= ttft_max_cutoff_ms")
	}
	if rb.HedgedRacingDelayMs < 0 {
		return fmt.Errorf("router_backend.hedged_racing_delay_ms must be >= 0")
	}
	if strings.TrimSpace(rb.CoordinatorFlopSubmitURL) != "" {
		if err := validateRouterBackendURL(rb.CoordinatorFlopSubmitURL, "router_backend.coordinator_flop_submit_url"); err != nil {
			return err
		}
	}
	if rb.SnapshotPollSeconds < 0 {
		return fmt.Errorf("router_backend.snapshot_poll_s must be >= 0")
	}
	if len(rb.SnapshotPublicKeys) > 0 {
		if _, err := rb.DecodeSnapshotPublicKeyring(); err != nil {
			return err
		}
	}
	if strings.TrimSpace(rb.SnapshotPath) != "" && len(rb.SnapshotPublicKeys) == 0 {
		return fmt.Errorf("router_backend.snapshot_public_keys must be configured when router_backend.snapshot_path is set")
	}
	if rb.Discovery.PollSeconds < 0 {
		return fmt.Errorf("router_backend.discovery.poll_s must be >= 0")
	}
	if rb.Discovery.TimeoutSeconds < 0 {
		return fmt.Errorf("router_backend.discovery.timeout_s must be >= 0")
	}
	if rb.Discovery.DefaultMaxOutputTokens < 0 || rb.Discovery.DefaultMaxOutputTokens > ModelMaxOutputTokensCeiling {
		return fmt.Errorf("router_backend.discovery.default_max_output_tokens must be in 0..%d", ModelMaxOutputTokensCeiling)
	}
	if rb.Discovery.DefaultContextWindow < 0 {
		return fmt.Errorf("router_backend.discovery.default_context_window must be >= 0")
	}
	var rbHost string
	if pu, err := url.Parse(strings.TrimSpace(rb.BaseURL)); err == nil {
		rbHost = strings.ToLower(pu.Host)
	}
	for i, src := range rb.Discovery.Sources {
		if err := validateRouterBackendURL(src.BaseURL, fmt.Sprintf("router_backend.discovery.sources[%d].base_url", i)); err != nil {
			return err
		}
		if src.HeaderTimeoutSeconds < 0 {
			return fmt.Errorf("router_backend.discovery.sources[%d].header_timeout_s must be >= 0", i)
		}
		if strings.TrimSpace(src.APIKey) == "" {
			if su, err := url.Parse(strings.TrimSpace(src.BaseURL)); err == nil {
				if strings.ToLower(su.Host) != rbHost {
					return fmt.Errorf("router_backend.discovery.sources[%d].api_key must be set when base_url host %q differs from router_backend host %q", i, strings.ToLower(su.Host), rbHost)
				}
			}
		}
	}
	if len(rb.Models) == 0 && len(rb.ImageModels) == 0 && len(rb.VideoModels) == 0 && len(rb.AudioModels) == 0 && strings.TrimSpace(rb.SnapshotPath) == "" && !rb.Discovery.Enabled {
		return fmt.Errorf("router_backend.models must contain at least one model when router_backend.enabled is true")
	}
	if err := ValidateRouterBackendImageModels(rb); err != nil {
		return err
	}
	if err := ValidateRouterBackendVideoModels(rb); err != nil {
		return err
	}
	if err := ValidateRouterBackendAudioModels(rb); err != nil {
		return err
	}
	if err := ValidateRouterBackendModels(rb, rb.Models); err != nil {
		return err
	}
	return validateRouterBackendFreeAccessModels(rb)
}

// validateRouterBackendFreeAccessModels checks that every enabled free access
// model's paid_model_id matches a configured model id or alias in rb.Models
// when static models are the sole source of truth (no discovery or snapshot).
func validateRouterBackendFreeAccessModels(rb RouterBackendConfig) error {
	if !rb.FreeAccess.Enabled || len(rb.Models) == 0 || rb.Discovery.Enabled || strings.TrimSpace(rb.SnapshotPath) != "" {
		return nil
	}
	known := make(map[string]struct{}, len(rb.Models)*4)
	add := func(v string) {
		if s := StripMalibuModelPrefix(v); s != "" {
			known[s] = struct{}{}
		}
		if n := NormalizeModelKey(v); n != "" {
			known[n] = struct{}{}
		}
	}
	for _, m := range rb.Models {
		add(m.ID)
		for _, alias := range m.Aliases {
			add(alias)
		}
	}
	for _, entry := range rb.FreeAccess.EffectiveModels() {
		paid := StripMalibuModelPrefix(entry.PaidModelID)
		paidNorm := NormalizeModelKey(entry.PaidModelID)
		_, okExact := known[paid]
		_, okNorm := known[paidNorm]
		if !okExact && !okNorm {
			return fmt.Errorf("router_backend.free_access model %q paid_model_id %q does not match any model id or alias in router_backend.models", entry.ModelID, entry.PaidModelID)
		}
	}
	return nil
}

// ValidateRouterBackendModels enforces the canonical model/alias/upstream
// invariants for both YAML config loading and signed route snapshots.
func ValidateRouterBackendModels(rb RouterBackendConfig, models []RouterBackendModelConfig) error {
	seenIDs := make(map[string]struct{}, len(models))
	seenNorm := make(map[string]string, len(models))
	for i, m := range models {
		id := strings.TrimSpace(m.ID)
		norm := NormalizeModelKey(id)
		if id == "" || norm == "" {
			return fmt.Errorf("router_backend.models[%d].id must be non-empty", i)
		}
		if strings.EqualFold(id, "default") || norm == "default" {
			return fmt.Errorf("router_backend.models[%d].id cannot use reserved key %q", i, "default")
		}
		if IsPoolModelID(id) {
			return fmt.Errorf("router_backend.models[%d].id cannot use pool/ namespace", i)
		}
		if m.ZDR && (len(m.Upstreams) > 0 || strings.TrimSpace(m.BaseURL) == "") {
			return fmt.Errorf("router_backend.models[%d].zdr applies only to a model's own base_url; set zdr on each upstream instead", i)
		}
		if strings.ContainsAny(id, " \t\r\n") {
			return fmt.Errorf("router_backend.models[%d].id contains invalid whitespace", i)
		}
		if _, dup := seenIDs[id]; dup {
			return fmt.Errorf("router_backend.models[%d].id duplicates %q", i, id)
		}
		if prev, dup := seenNorm[norm]; dup {
			return fmt.Errorf("router_backend.models[%d].id %q collides with %q under normalization", i, id, prev)
		}
		seenIDs[id] = struct{}{}
		seenNorm[norm] = id
		for j, rawAlias := range m.Aliases {
			alias := strings.TrimSpace(rawAlias)
			aliasNorm := NormalizeModelKey(alias)
			if alias == "" || aliasNorm == "" {
				return fmt.Errorf("router_backend.models[%d].aliases[%d] must be non-empty", i, j)
			}
			if strings.EqualFold(alias, "default") || aliasNorm == "default" {
				return fmt.Errorf("router_backend.models[%d].aliases[%d] cannot alias reserved key %q", i, j, "default")
			}
			if IsPoolModelID(alias) {
				return fmt.Errorf("router_backend.models[%d].aliases[%d] cannot use pool/ namespace", i, j)
			}
			if strings.ContainsAny(alias, " \t\r\n") {
				return fmt.Errorf("router_backend.models[%d].aliases[%d] contains invalid whitespace", i, j)
			}
		}
		if strings.TrimSpace(m.UpstreamID) == "" && len(m.Upstreams) == 0 {
			return fmt.Errorf("router_backend.models[%d].upstream_id must be non-empty", i)
		}
		if strings.TrimSpace(m.BaseURL) != "" {
			if err := validateRouterBackendURL(m.BaseURL, fmt.Sprintf("router_backend.models[%d].base_url", i)); err != nil {
				return err
			}
			// Prevent sending the master router_backend.api_key to an unrelated
			// host when per-model api_key is omitted (e.g. signed route snapshots).
			if strings.TrimSpace(m.APIKey) == "" && strings.TrimSpace(rb.BaseURL) != "" {
				if rbURL, err := url.Parse(strings.TrimSpace(rb.BaseURL)); err == nil {
					if mURL, err := url.Parse(strings.TrimSpace(m.BaseURL)); err == nil {
						if strings.ToLower(mURL.Host) != strings.ToLower(rbURL.Host) {
							return fmt.Errorf("router_backend.models[%d].api_key must be set when base_url host %q differs from router_backend host %q", i, strings.ToLower(mURL.Host), strings.ToLower(rbURL.Host))
						}
					}
				}
			}
		}
		if strings.TrimSpace(m.EHBPUpstreamURL) != "" {
			if err := validateRouterBackendURL(m.EHBPUpstreamURL, fmt.Sprintf("router_backend.models[%d].ehbp_upstream_url", i)); err != nil {
				return err
			}
		}
		if m.HeaderTimeoutSeconds < 0 {
			return fmt.Errorf("router_backend.models[%d].header_timeout_s must be >= 0", i)
		}
		if m.ImageTokenBound < 0 {
			return fmt.Errorf("router_backend.models[%d].image_token_bound must be >= 0", i)
		}
		if m.InlineRemoteImageURLs != nil && *m.InlineRemoteImageURLs {
			if m.AllowRemoteImageURLs {
				return fmt.Errorf("router_backend.models[%d]: allow_remote_image_urls and inline_remote_image_urls cannot both be true", i)
			}
			if !m.Vision {
				return fmt.Errorf("router_backend.models[%d]: inline_remote_image_urls requires vision: true", i)
			}
		}
		// When m.APIKey is empty, upstreams that omit api_key inherit rb.APIKey,
		// so their host must match rb.BaseURL's host. When m.APIKey is set, they
		// inherit m.APIKey, so their host must match m.BaseURL (or rb.BaseURL).
		credHostURL := strings.TrimSpace(rb.BaseURL)
		if strings.TrimSpace(m.APIKey) != "" && strings.TrimSpace(m.BaseURL) != "" {
			credHostURL = strings.TrimSpace(m.BaseURL)
		}
		var parentHost string
		if pu, err := url.Parse(credHostURL); err == nil {
			parentHost = strings.ToLower(pu.Host)
		}
		for j, u := range m.Upstreams {
			if err := validateRouterBackendURL(u.BaseURL, fmt.Sprintf("router_backend.models[%d].upstreams[%d].base_url", i, j)); err != nil {
				return err
			}
			if u.HeaderTimeoutSeconds < 0 {
				return fmt.Errorf("router_backend.models[%d].upstreams[%d].header_timeout_s must be >= 0", i, j)
			}
			if strings.TrimSpace(u.UpstreamID) == "" && strings.TrimSpace(m.UpstreamID) == "" {
				return fmt.Errorf("router_backend.models[%d].upstreams[%d].upstream_id must be non-empty when model upstream_id is empty", i, j)
			}
			if strings.TrimSpace(u.APIKey) == "" {
				if parsedUp, err := url.Parse(strings.TrimSpace(u.BaseURL)); err == nil {
					upHost := strings.ToLower(parsedUp.Host)
					if upHost != parentHost {
						return fmt.Errorf("router_backend.models[%d].upstreams[%d].api_key must be set when base_url host %q differs from parent host %q", i, j, upHost, parentHost)
					}
				}
			}
		}
		if m.MaxOutputTokens < 0 || (!rb.Discovery.Enabled && m.MaxOutputTokens <= 0) || m.MaxOutputTokens > ModelMaxOutputTokensCeiling {
			if rb.Discovery.Enabled {
				return fmt.Errorf("router_backend.models[%d].max_output_tokens must be in 0..%d", i, ModelMaxOutputTokensCeiling)
			}
			return fmt.Errorf("router_backend.models[%d].max_output_tokens must be in 1..%d", i, ModelMaxOutputTokensCeiling)
		}
		if (!rb.Discovery.Enabled && m.ContextWindow <= 0) || m.ContextWindow < 0 {
			return fmt.Errorf("router_backend.models[%d].context_window must be > 0", i)
		}
		if m.CreatedAt < 0 {
			return fmt.Errorf("router_backend.models[%d].created_at must be >= 0", i)
		}
		if !ValidReasoningFieldValue(m.ReasoningField) {
			return fmt.Errorf("router_backend.models[%d].reasoning_field %q is invalid", i, m.ReasoningField)
		}
		if len(m.SupportedReasoningEfforts) > 16 {
			return fmt.Errorf("router_backend.models[%d].supported_reasoning_efforts must have <= 16 entries", i)
		}
		supportedSet := make(map[string]struct{}, len(m.SupportedReasoningEfforts))
		for j, effort := range m.SupportedReasoningEfforts {
			if !ValidReasoningEffortValue(effort) {
				return fmt.Errorf("router_backend.models[%d].supported_reasoning_efforts[%d] %q is invalid", i, j, effort)
			}
			supportedSet[strings.ToLower(strings.TrimSpace(effort))] = struct{}{}
		}
		if len(m.ReasoningEffortMap) > 16 {
			return fmt.Errorf("router_backend.models[%d].reasoning_effort_map must have <= 16 entries", i)
		}
		seenMapKeys := make(map[string]struct{}, len(m.ReasoningEffortMap))
		for k, v := range m.ReasoningEffortMap {
			if !ValidReasoningEffortValue(k) || !ValidReasoningEffortValue(v) {
				return fmt.Errorf("router_backend.models[%d].reasoning_effort_map entry %q -> %q is invalid", i, k, v)
			}
			normKey := strings.ToLower(strings.TrimSpace(k))
			if _, dup := seenMapKeys[normKey]; dup {
				return fmt.Errorf("router_backend.models[%d].reasoning_effort_map contains colliding key %q", i, k)
			}
			seenMapKeys[normKey] = struct{}{}
			if len(supportedSet) > 0 {
				normVal := strings.ToLower(strings.TrimSpace(v))
				if _, ok := supportedSet[normVal]; !ok {
					return fmt.Errorf("router_backend.models[%d].reasoning_effort_map target %q not in supported_reasoning_efforts", i, v)
				}
			}
		}
	}
	seenAliasLower := make(map[string]string, len(models))
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		seenAliasLower[strings.ToLower(id)] = id
	}
	for i, m := range models {
		id := strings.TrimSpace(m.ID)
		for j, rawAlias := range m.Aliases {
			alias := strings.TrimSpace(rawAlias)
			lower := strings.ToLower(alias)
			if prev, exists := seenAliasLower[lower]; exists && prev != id {
				return fmt.Errorf("router_backend.models[%d].aliases[%d] %q collides with model %q", i, j, alias, prev)
			}
			aliasNorm := NormalizeModelKey(alias)
			if prev, exists := seenNorm[aliasNorm]; exists && prev != id {
				return fmt.Errorf("router_backend.models[%d].aliases[%d] %q collides with model %q under normalization", i, j, alias, prev)
			}
			seenAliasLower[lower] = id
			if aliasNorm != "" {
				seenNorm[aliasNorm] = id
			}
		}
	}
	return nil
}

// ValidateWholesaleAccountIDs checks wholesale account ID slices in both static
// gateway config and signed runtime policy documents.
func ValidateWholesaleAccountIDs(ids []string) error {
	return validateWholesaleAccountIDs(ids)
}

func validateWholesaleAccountIDs(ids []string) error {
	seen := map[string]struct{}{}
	for i, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			return fmt.Errorf("auth.wholesale_account_ids[%d] must be non-empty", i)
		}
		if strings.HasPrefix(id, "demo:") {
			return fmt.Errorf("auth.wholesale_account_ids[%d] must not be a demo identity", i)
		}
		if _, ok := seen[id]; ok {
			return fmt.Errorf("auth.wholesale_account_ids duplicates %q", id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

func validateWalletSessionsConfig(c Config) error {
	ws := c.Auth.WalletSessions
	if ws.BearerPrefix == "" {
		ws.BearerPrefix = "mps_"
	}
	if ws.BearerPrefix != "mps_" {
		return fmt.Errorf("auth.wallet_sessions.bearer_prefix must be mps_")
	}
	if ws.BearerPrefix == c.Auth.KeyPrefix {
		return fmt.Errorf("auth.wallet_sessions.bearer_prefix must differ from auth.key_prefix")
	}
	if !ws.Enabled {
		return nil
	}
	if ws.MaxSessionTTLSeconds <= 0 || ws.MaxChallengeTTLSeconds <= 0 || ws.MaxChallengeTTLSeconds > ws.MaxSessionTTLSeconds {
		return fmt.Errorf("auth.wallet_sessions TTL settings must be positive and challenge TTL must not exceed session TTL")
	}
	if ws.MaxTotalTokenCap <= 0 || ws.MaxPerRequestTokenCap <= 0 || ws.MaxPerRequestTokenCap > ws.MaxTotalTokenCap {
		return fmt.Errorf("auth.wallet_sessions token caps must be positive and per-request cap must not exceed total cap")
	}
	if ws.MaxPerRequestTokenCap > c.Limits.MaxTokensPerRequest {
		return fmt.Errorf("auth.wallet_sessions.max_per_request_token_cap must be <= limits.max_tokens_per_request")
	}
	if ws.MaxActiveSessionsPerAccount <= 0 || ws.MaxActiveSessionsPerWallet <= 0 {
		return fmt.Errorf("auth.wallet_sessions active session limits must be positive")
	}
	if ws.ChallengeIssuancePerIPPerHour <= 0 || ws.SessionIssuancePerAccountPerHour <= 0 {
		return fmt.Errorf("auth.wallet_sessions issuance limits must be positive")
	}
	if ws.ChallengeBodyBytes <= 0 || ws.RegistrationBodyBytes <= 0 {
		return fmt.Errorf("auth.wallet_sessions body byte limits must be positive")
	}
	if ws.SignatureMaxAgeSeconds <= 0 || ws.SignatureMaxFutureSkewSeconds < 0 || ws.SignatureMaxFutureSkewSeconds >= ws.SignatureMaxAgeSeconds {
		return fmt.Errorf("auth.wallet_sessions signature freshness settings are invalid")
	}
	if ws.MetadataRequestsPerMinute <= 0 || ws.ReplayMaxRowsPerSession <= 0 || ws.ReplayMaxBytesPerSession <= 0 {
		return fmt.Errorf("auth.wallet_sessions metadata and replay limits must be positive")
	}
	if len(ws.BearerHashKeys) == 0 {
		return fmt.Errorf("auth.wallet_sessions.bearer_hash_keys must be set when wallet sessions are enabled")
	}
	if strings.TrimSpace(ws.CurrentBearerHashKeyID) == "" {
		return fmt.Errorf("auth.wallet_sessions.current_bearer_hash_key_id must be set when wallet sessions are enabled")
	}
	if _, ok := ws.BearerHashKeys[ws.CurrentBearerHashKeyID]; !ok {
		return fmt.Errorf("auth.wallet_sessions.current_bearer_hash_key_id must reference bearer_hash_keys")
	}
	for keyID, secret := range ws.BearerHashKeys {
		if strings.TrimSpace(keyID) == "" {
			return fmt.Errorf("auth.wallet_sessions.bearer_hash_keys contains an empty key id")
		}
		if err := requireSecretBytes("auth.wallet_sessions.bearer_hash_keys."+keyID, secret, 32); err != nil {
			return err
		}
	}
	for _, keyID := range append(append([]string{}, ws.PreviousBearerHashKeyIDs...), ws.RetiringBearerHashKeyIDs...) {
		if _, ok := ws.BearerHashKeys[keyID]; !ok {
			return fmt.Errorf("auth.wallet_sessions previous/retiring bearer key id %q must reference bearer_hash_keys", keyID)
		}
	}
	if len(ws.RetiringBearerHashKeyIDs) > 0 && !ws.AllowUnsafeKeyRetirement {
		return fmt.Errorf("auth.wallet_sessions retiring bearer hash keys require allow_unsafe_key_retirement in v0.1")
	}
	if err := requireSecretBytes("auth.wallet_sessions.wallet_fingerprint_secret", ws.WalletFingerprintSecret, 32); err != nil {
		return err
	}
	if strings.TrimSpace(ws.WalletFingerprintSecretVersion) == "" {
		return fmt.Errorf("auth.wallet_sessions.wallet_fingerprint_secret_version must be set when wallet sessions are enabled")
	}
	if ws.WalletFingerprintSecretVersion != "v1" {
		return fmt.Errorf("auth.wallet_sessions wallet_fingerprint_secret rotation is not supported in v0.1")
	}
	return rejectWalletSessionSecretReuse(c)
}

// validateTrustedPoolsConfig enforces SPEC-042 gateway config hygiene. When
// disabled (default) any account_pools content is inert and not validated.
// When enabled with static account_pools, every account id and pool id MUST be
// non-empty and every pool id MUST be safe to carry in the coordinator-bound
// X-MacProvider-Pool header (1-128 bytes, no C0/DEL/C1 control bytes) — an id
// the coordinator's opaque header sanitizer would reject decodes to empty there
// and would be routed as GLOBAL, a silent pool->global spill (SPEC-042-R002
// forbids that), so it is rejected at config load instead.
func validateTrustedPoolsConfig(c Config) error {
	tp := c.Features.TrustedPools
	if tp.RejectionTimingFloorMS < 0 {
		return fmt.Errorf("features.trusted_pools.rejection_timing_floor_ms must be >= 0")
	}
	if tp.RejectionTimingFloorMS > 0 && tp.RejectionTimingFloorMS < 50 {
		return fmt.Errorf("features.trusted_pools.rejection_timing_floor_ms must be >= 50 (got %d)", tp.RejectionTimingFloorMS)
	}
	if !tp.Enabled {
		return nil
	}
	for accountID, pools := range tp.AccountPools {
		if strings.TrimSpace(accountID) == "" {
			return fmt.Errorf("features.trusted_pools.account_pools contains an empty account id")
		}
		for _, poolID := range pools {
			if strings.TrimSpace(poolID) == "" {
				return fmt.Errorf("features.trusted_pools.account_pools[%q] contains an empty pool id", accountID)
			}
			if !PoolIDHeaderSafe(poolID) {
				return fmt.Errorf("features.trusted_pools.account_pools[%q] pool id %q is not a valid header value (1-128 bytes, no control characters)", accountID, poolID)
			}
			if !PoolIDBase64URLShape(poolID) || !PoolIDCanonicalShape(poolID) {
				return fmt.Errorf("features.trusted_pools.account_pools[%q] pool id %q must be 22-char base64url(SHA256(identity core)[0:16])", accountID, poolID)
			}
		}
	}
	return nil
}

// PoolIDBase64URLShape rejects pool ids outside the base64url alphabet
// (A-Za-z0-9-_). SPEC-042-R001 derives pool_id as base64url(SHA256(identity
// core)[0:16]); a value with spaces, punctuation, or non-ASCII cannot be a
// canonical pool_id even though it may be header-safe.
func PoolIDBase64URLShape(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '_' {
			continue
		}
		return false
	}
	return true
}

// PoolIDCanonicalShape pins the encoded length of
// base64url(SHA256(identity core)[0:16]) without padding.
func PoolIDCanonicalShape(v string) bool {
	return len(v) == 22
}

// PoolIDHeaderSafe mirrors the coordinator's sanitizeOpaqueHeader byte rules
// (phase4 buyer/server.go): 1-128 bytes, valid UTF-8, no C0 (0x00-0x1f), DEL
// (0x7f), or C1 (0x80-0x9f) bytes. A base64url pool_id (A-Za-z0-9-_) passes.
// Kept here (not imported) because the two modules are intentionally separate.
func PoolIDHeaderSafe(v string) bool {
	if v == "" || len(v) > 128 || !utf8.ValidString(v) {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if b < 0x20 || b == 0x7f || (b >= 0x80 && b <= 0x9f) {
			return false
		}
	}
	return true
}

func validateRelayBlindRequestsConfig(c Config) error {
	rb := c.Features.RelayBlindRequests
	if !rb.Enabled {
		return nil
	}
	if len(rb.Algorithms) == 0 {
		return fmt.Errorf("features.relay_blind_requests.algorithms must include x25519-hkdf-sha256-a256gcm-v1 when relay-blind requests are enabled")
	}
	for i, alg := range rb.Algorithms {
		if strings.TrimSpace(alg) != "x25519-hkdf-sha256-a256gcm-v1" {
			return fmt.Errorf("features.relay_blind_requests.algorithms[%d] must be x25519-hkdf-sha256-a256gcm-v1", i)
		}
	}
	if rb.ReplayRetentionSeconds <= 0 {
		return fmt.Errorf("features.relay_blind_requests.replay_retention_seconds must be > 0 when relay-blind requests are enabled")
	}
	if rb.TimestampMaxSkewSeconds <= 0 || rb.TimestampMaxSkewSeconds >= rb.ReplayRetentionSeconds {
		return fmt.Errorf("features.relay_blind_requests timestamp skew must be > 0 and less than replay retention")
	}
	if rb.RouteReservationTTLSeconds <= 0 || rb.RouteReservationTTLSeconds > rb.ReplayRetentionSeconds {
		return fmt.Errorf("features.relay_blind_requests.route_reservation_ttl_seconds must be > 0 and <= replay_retention_seconds")
	}
	if rb.MaxEncryptedRequestBytes <= 0 || rb.MaxEncryptedRequestBytes > c.Limits.RequestBodyBytes {
		return fmt.Errorf("features.relay_blind_requests.max_encrypted_request_bytes must be > 0 and <= limits.request_body_bytes")
	}
	if rb.MetadataRequestsPerMinute <= 0 || rb.ReplayMaxRowsPerAccount <= 0 || rb.ReplayMaxBytesPerAccount <= 0 {
		return fmt.Errorf("features.relay_blind_requests metadata replay limits must be > 0 when relay-blind requests are enabled")
	}
	return nil
}

func validatePrivacyClassConfig(c Config) error {
	if c.Features.PrivacyClass.Enabled && !c.Features.RelayBlindRequests.Enabled {
		return fmt.Errorf("features.privacy_class.enabled requires features.relay_blind_requests.enabled")
	}
	switch c.Features.PrivacyClass.CodeBoundDisclosureStrings {
	case "", PrivacyDisclosureStringsV050, PrivacyDisclosureStringsV0110:
	default:
		return fmt.Errorf("features.privacy_class.code_bound_disclosure_strings must be %q or %q", PrivacyDisclosureStringsV050, PrivacyDisclosureStringsV0110)
	}
	return nil
}

func requireSecretBytes(field, secret string, minBytes int) error {
	if len([]byte(secret)) < minBytes {
		return fmt.Errorf("%s must contain at least %d bytes of secret material", field, minBytes)
	}
	return nil
}

func rejectWalletSessionSecretReuse(c Config) error {
	ws := c.Auth.WalletSessions
	existing := []namedSecret{
		{name: "coordinator.operator_key", value: strings.TrimSpace(c.Coordinator.OperatorKey)},
		{name: "coordinator.service_token", value: strings.TrimSpace(c.Coordinator.ServiceToken)},
		{name: "coordinator.payout_token", value: strings.TrimSpace(c.Coordinator.PayoutToken)},
		{name: "admin.operator_key", value: strings.TrimSpace(c.Admin.OperatorKey)},
		{name: "admin.replication_key", value: strings.TrimSpace(c.Admin.ReplicationKey)},
		{name: "admin.read_key", value: strings.TrimSpace(c.Admin.ReadKey)},
		{name: "auth.key_hash_secret", value: strings.TrimSpace(c.Auth.KeyHashSecret)},
		{name: "auth.demo.signing_secret", value: strings.TrimSpace(c.Auth.Demo.SigningSecret)},
		{name: "auth.oauth.github.client_secret", value: strings.TrimSpace(c.Auth.OAuth.GitHub.ClientSecret)},
		{name: "auth.oauth.google.client_secret", value: strings.TrimSpace(c.Auth.OAuth.Google.ClientSecret)},
	}
	walletSecrets := []namedSecret{
		{name: "auth.wallet_sessions.wallet_fingerprint_secret", value: strings.TrimSpace(ws.WalletFingerprintSecret)},
	}
	for keyID, secret := range ws.BearerHashKeys {
		walletSecrets = append(walletSecrets, namedSecret{
			name:  "auth.wallet_sessions.bearer_hash_keys." + keyID,
			value: strings.TrimSpace(secret),
		})
	}
	sort.Slice(walletSecrets[1:], func(i, j int) bool {
		return walletSecrets[i+1].name < walletSecrets[j+1].name
	})
	for _, walletSecret := range walletSecrets {
		for _, existingSecret := range existing {
			if walletSecret.value != "" && existingSecret.value != "" && walletSecret.value == existingSecret.value {
				return fmt.Errorf("%s must differ from %s", walletSecret.name, existingSecret.name)
			}
		}
	}
	seenWalletSecrets := map[string]string{}
	for _, walletSecret := range walletSecrets {
		if walletSecret.value == "" {
			continue
		}
		if previousField, ok := seenWalletSecrets[walletSecret.value]; ok {
			return fmt.Errorf("%s must differ from %s", walletSecret.name, previousField)
		}
		seenWalletSecrets[walletSecret.value] = walletSecret.name
	}
	return nil
}

type namedSecret struct {
	name  string
	value string
}

func (c Config) TrustedProxyNets() ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(c.Proxy.TrustedCIDRs))
	for _, raw := range c.Proxy.TrustedCIDRs {
		_, network, err := parseCIDROrIP(raw)
		if err != nil {
			return nil, err
		}
		nets = append(nets, network)
	}
	return nets, nil
}

func parseCIDROrIP(raw string) (string, *net.IPNet, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil, fmt.Errorf("empty")
	}
	if strings.Contains(raw, "/") {
		ip, network, err := net.ParseCIDR(raw)
		if err != nil {
			return "", nil, err
		}
		network.IP = ip
		return raw, network, nil
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		return "", nil, fmt.Errorf("invalid IP")
	}
	bits := 32
	if ip.To4() == nil {
		bits = 128
	}
	return raw, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}, nil
}

func requireURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s must be an absolute URL", field)
	}
	return nil
}

func validateReturnToAllowlistEntry(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s must be an absolute URL", field)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "http" || scheme == "https" {
		return nil
	}
	switch scheme {
	case "javascript", "data", "file", "vbscript", "blob", "about":
		return fmt.Errorf("%s uses forbidden scheme %q", field, scheme)
	}
	if len(scheme) == 0 || scheme[0] < 'a' || scheme[0] > 'z' {
		return fmt.Errorf("%s uses invalid custom scheme %q", field, scheme)
	}
	for i := 1; i < len(scheme); i++ {
		c := scheme[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '.' || c == '-'
		if !isValid {
			return fmt.Errorf("%s uses invalid custom scheme %q", field, scheme)
		}
	}
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#\\") {
		return fmt.Errorf("%s custom-scheme URL must not contain userinfo, query, fragment, or backslash", field)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return fmt.Errorf("%s custom-scheme URL must not contain whitespace or control characters", field)
		}
	}
	for _, seg := range strings.Split(u.Path, "/") {
		lower := strings.ToLower(seg)
		if seg == "." || seg == ".." || lower == "%2e" || lower == "%2e%2e" {
			return fmt.Errorf("%s custom-scheme URL must not contain dot segments", field)
		}
	}
	return nil
}

// SettlementJournalDir resolves the #763 journal directory. An explicit
// settlement.journal_dir wins; otherwise it is a sibling of the sqlite file,
// which keeps the journal on the same volume as the database it protects (a
// journal on a different, unmounted volume would fail open silently).
func (c Config) SettlementJournalDir() string {
	if dir := strings.TrimSpace(c.Settlement.JournalDir); dir != "" {
		return dir
	}
	return filepath.Join(filepath.Dir(c.Storage.DBPath), "settlement-journal")
}

func (c Config) Address() string {
	return fmt.Sprintf("%s:%d", c.Listen.BindAddress, c.Listen.Port)
}

// UpstreamCoordinatorBearer returns the credential the gateway sends on
// UPSTREAM /internal/* calls to the coordinator (M3-2 / SECU-4). After
// PR #87 item 3, this is the
// gateway_service_token ONLY — the legacy OperatorKey fallback was
// removed once 30 days of clean audit-log evidence showed zero
// gateway-origin operator_key admits on /internal/*. Empty return means
// the gateway is misconfigured; Validate guarantees ServiceToken is
// non-empty, so this only returns "" if a future caller bypasses Load.
func (c CoordinatorConfig) UpstreamCoordinatorBearer() string {
	return c.ServiceToken
}

// MinPayoutTokenBytes is the minimum length of coordinator.payout_token.
const MinPayoutTokenBytes = 32

// validatePayoutToken checks coordinator.payout_token when it is set.
func (c CoordinatorConfig) validatePayoutToken() error {
	payoutToken := strings.TrimSpace(c.PayoutToken)
	if payoutToken == "" {
		return nil
	}
	if len([]byte(payoutToken)) < MinPayoutTokenBytes {
		return fmt.Errorf("coordinator.payout_token must be at least %d bytes", MinPayoutTokenBytes)
	}
	if payoutTokenEntropyBitsPerByte(payoutToken) < 3.5 {
		return fmt.Errorf("coordinator.payout_token is too repetitive: generate it with `openssl rand -hex 32`")
	}
	if payoutToken == strings.TrimSpace(c.ServiceToken) {
		return fmt.Errorf("coordinator.payout_token must differ from coordinator.service_token")
	}
	if payoutToken == strings.TrimSpace(c.OperatorKey) {
		return fmt.Errorf("coordinator.payout_token must differ from coordinator.operator_key")
	}
	return nil
}

// payoutTokenEntropyBitsPerByte is the Shannon entropy of s per byte, the
// measure the coordinator's secret strength check uses.
func payoutTokenEntropyBitsPerByte(s string) float64 {
	if s == "" {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	bits := 0.0
	for _, c := range counts {
		if c > 0 {
			p := float64(c) / n
			bits -= p * math.Log2(p)
		}
	}
	return bits
}

// PayoutRouteBearer returns the credential the gateway sends on the
// coordinator seller-ledger and account payout routes: PayoutToken when set,
// otherwise the general service token.
func (c CoordinatorConfig) PayoutRouteBearer() string {
	if payoutToken := strings.TrimSpace(c.PayoutToken); payoutToken != "" {
		return payoutToken
	}
	return c.ServiceToken
}

func (c Config) CoordinatorTimeout() time.Duration {
	return time.Duration(c.Timeouts.CoordinatorRequestSeconds) * time.Second
}

// CoordinatorHeaderTimeout is the max time to wait for the coordinator to
// start sending response headers after the request is fully written. Both
// modes can defer header-commit until the full request budget elapses:
//   - Non-streaming: coordinator buffers the entire response, so headers
//     arrive at completion (bounded by provider inference latency).
//   - Streaming (post-#92): headers wait for the first commit-worthy SSE
//     event from the provider; pre-event garbage no longer commits.
//
// Therefore this MUST be >= max(CoordinatorAdmissionSeconds, effective
// NonStreamRequestSeconds) so a slow first-event stream or slow non-streaming
// completion does not false-fail as coordinator_unavailable before its phase
// budget has elapsed. The deploy-time guard at
// coordinator/dist/check-deploy-config.sh C2b enforces this.
func (c Config) CoordinatorHeaderTimeout() time.Duration {
	return time.Duration(c.Timeouts.CoordinatorHeaderTimeoutSeconds) * time.Second
}

// MaxUnlimitedPaceMaxWaitSeconds is the largest slow-lane hold: 60 s under
// the 5 minute response-header idle timeout of agent clients, which also
// has to cover the last admit, the Unlimited slot wait and the upstream's
// time to first byte after the hold.
const MaxUnlimitedPaceMaxWaitSeconds = 240

func (c Config) StreamingIdleTimeout() time.Duration {
	return time.Duration(c.Timeouts.StreamingIdleMS) * time.Millisecond
}

// The accessors below back the issue #760 per-phase deadlines. See
// TimeoutsConfig for what each phase bounds and
// gateway/internal/router/request_deadlines.go for how they are armed.

// CoordinatorConnectTimeout bounds TCP dial + TLS handshake on the
// coordinator transport. It is deliberately NOT applied to response headers:
// making the header timeout this short reintroduces the #92/#171 regression
// where a slow-but-valid first SSE event false-failed as coordinator_unavailable.
func (c Config) CoordinatorConnectTimeout() time.Duration {
	return time.Duration(c.Timeouts.CoordinatorConnectSeconds) * time.Second
}

// CoordinatorAdmissionTimeout bounds gateway first byte of request to
// coordinator response headers, across the whole 503/502 retry loop.
func (c Config) CoordinatorAdmissionTimeout() time.Duration {
	return time.Duration(c.Timeouts.CoordinatorAdmissionSeconds) * time.Second
}

// FirstTokenTimeout bounds response headers to the first content-bearing
// streaming delta. Unset (0) derives min(120s, the transport header timeout):
// the header timeout already acts as a de-facto first-token bound (streaming
// headers commit at the first SSE event, post-#92), so the derived budget can
// never promise more time than the transport allows, and short-header configs
// (CI fixtures, conservative prod overlays) keep booting unchanged (#760 CI
// integration failure).
func (c Config) FirstTokenTimeout() time.Duration {
	if c.Timeouts.FirstTokenSeconds <= 0 {
		derived := 120 * time.Second
		if header := c.CoordinatorHeaderTimeout(); header > 0 && header < derived {
			derived = header
		}
		return derived
	}
	return time.Duration(c.Timeouts.FirstTokenSeconds) * time.Second
}

// FirstTokenTimeoutForPrompt is the first-token budget for a prompt of
// promptTokens estimated tokens: FirstTokenTimeout plus the prefill time at
// first_token_prefill_tokens_per_second, never below FirstTokenTimeout and
// never above stream_ceiling_max_seconds (SPEC-006-R026). Validate keeps the
// ceiling positive; the limit <= 0 branches only guard the arithmetic.
func (c Config) FirstTokenTimeoutForPrompt(promptTokens int64) time.Duration {
	base := c.FirstTokenTimeout()
	limit := time.Duration(c.Timeouts.StreamCeilingMaxSeconds) * time.Second
	if limit > 0 && base >= limit {
		return limit
	}
	prefillSeconds := c.PrefillAllowanceSeconds(promptTokens)
	if prefillSeconds == 0 {
		return base
	}
	if limit <= 0 || prefillSeconds >= int64((limit-base)/time.Second) {
		if limit <= 0 {
			return base
		}
		return limit
	}
	return base + time.Duration(prefillSeconds)*time.Second
}

// PrefillAllowanceSeconds is ceil(promptTokens /
// first_token_prefill_tokens_per_second), the time SPEC-006-R026 allows a
// provider to prefill a prompt of promptTokens estimated tokens. It is 0 when
// scaling is disabled (rate 0) or the prompt is empty, and saturates instead of
// overflowing; callers clamp it.
func (c Config) PrefillAllowanceSeconds(promptTokens int64) int64 {
	rate := int64(c.Timeouts.FirstTokenPrefillTokensPerSecond)
	if rate <= 0 || promptTokens <= 0 {
		return 0
	}
	prefillSeconds := promptTokens / rate
	if promptTokens%rate != 0 {
		prefillSeconds++
	}
	return prefillSeconds
}

// NonStreamRequestTimeout is the flat wall retained for non-streaming
// requests. Unset (0) inherits CoordinatorTimeout so a pre-#760 config that
// raised only coordinator_request_seconds keeps its non-streaming bound
// (#760 audit, architect lane).
func (c Config) NonStreamRequestTimeout() time.Duration {
	if c.Timeouts.NonStreamRequestSeconds <= 0 {
		return c.CoordinatorTimeout()
	}
	return time.Duration(c.Timeouts.NonStreamRequestSeconds) * time.Second
}
