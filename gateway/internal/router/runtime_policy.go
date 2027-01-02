package router

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
)

var (
	gatewayPolicyPublicIDPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	gatewayPolicyCanonicalKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/+-]{0,255}$`)
	gatewayPolicyRoutedKeyPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._/+-]{0,255}$`)
	gatewayPolicyRelayAliasPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/+-]{0,255}$`)
	gatewayPolicyVideoTokenPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)
)

const (
	GatewayPolicySchemaV1        = "macprovider.gateway-policy.v1"
	GatewayPolicySignatureDomain = "macprovider.gateway-policy.v1\n"

	maxGatewayPolicyEnvelopeBytes       = 512 << 10
	maxGatewayPolicyDecodedBytes        = 256 << 10
	maxGatewayPolicyMapEntries          = 256
	gatewayPolicyMaxFutureSkew          = 5 * time.Minute
	gatewayPolicyMaxContextWindow       = 4_000_000
	gatewayPolicyMaxHeaderTimeoutSec    = 600
	gatewayPolicyMaxRelayAliases        = 16
	gatewayPolicyMaxRelayEfforts        = 16
	gatewayPolicyMaxOwnedByLen          = 128
	gatewayPolicyMaxRelayStringLen      = 256
	gatewayPolicyMaxVideoSizes          = 32
	gatewayPolicyMaxVideoSecondsEntries = 32
)

var allowedGatewayPolicyRelayPaths = map[string]struct{}{
	"/_relay/mlx":    {},
	"/_relay/gpt":    {},
	"/_relay/claude": {},
	"/_relay/gemini": {},
	"/_relay/or":     {},
	"/_relay/text":   {},
}

var allowedGatewayPolicyVideoRelayPaths = map[string]struct{}{
	"/_relay/video": {},
}

var allowedGatewayPolicyInputRefModes = map[string]struct{}{
	"":                                       {},
	config.InputReferenceModeFormURL:         {},
	config.InputReferenceModeMetadataContent: {},
}

// GatewayPolicyRateCardEntry carries explicit per-Mtok credit prices for one
// routed-only model inside the signed gateway_policy bundle.
type GatewayPolicyRateCardEntry struct {
	PromptCreditsPerMtok         *int64 `json:"prompt_credits_per_mtok"`
	PromptCacheHitCreditsPerMtok *int64 `json:"prompt_cache_hit_credits_per_mtok"`
	CompletionCreditsPerMtok     *int64 `json:"completion_credits_per_mtok"`
}

// GatewayPolicyRelayRoute describes one non-secret standard Relay-routed text
// model. Sealed TEE routes, inline credentials, and arbitrary base URLs are
// structurally excluded and rejected by DisallowUnknownFields.
type GatewayPolicyRelayRoute struct {
	ID                        string            `json:"id"`
	UpstreamID                string            `json:"upstream_id"`
	RelayPath                 string            `json:"relay_path"`
	Aliases                   []string          `json:"aliases,omitempty"`
	OwnedBy                   string            `json:"owned_by,omitempty"`
	MaxOutputTokens           int64             `json:"max_output_tokens"`
	ContextWindow             int               `json:"context_window"`
	Reasoning                 bool              `json:"reasoning,omitempty"`
	SupportedReasoningEfforts []string          `json:"supported_reasoning_efforts,omitempty"`
	ReasoningEffortMap        map[string]string `json:"reasoning_effort_map,omitempty"`
	ReasoningField            string            `json:"reasoning_field,omitempty"`
	Tools                     bool              `json:"tools,omitempty"`
	CustomTools               *bool             `json:"custom_tools,omitempty"`
	ResponseFormat            bool              `json:"response_format,omitempty"`
	Vision                    bool              `json:"vision,omitempty"`
	InlineRemoteImageURLs     *bool             `json:"inline_remote_image_urls,omitempty"`
	ZDR                       bool              `json:"zdr,omitempty"`
	CreatedAt                 int64             `json:"created_at,omitempty"`
	HeaderTimeoutSeconds      int               `json:"header_timeout_s,omitempty"`
	DisableAnthropicNative    bool              `json:"disable_anthropic_native,omitempty"`
}

// GatewayPolicyVideoRelayRoute describes one non-secret, public-only
// Relay-routed video model. Inline credentials, arbitrary base URLs, sealed
// TEE fields, and account restriction lists are structurally excluded and
// rejected by DisallowUnknownFields. Pricing comes from billing.media_rate_card
// and unpriced models fail closed at admit time (media_model_unpriced).
type GatewayPolicyVideoRelayRoute struct {
	ID                 string   `json:"id"`
	UpstreamID         string   `json:"upstream_id"`
	RelayPath          string   `json:"relay_path"`
	Aliases            []string `json:"aliases,omitempty"`
	OwnedBy            string   `json:"owned_by,omitempty"`
	Sizes              []string `json:"sizes"`
	Seconds            []int    `json:"seconds"`
	TimeoutSeconds     int      `json:"timeout_s,omitempty"`
	ContentTTLSeconds  int      `json:"content_ttl_s,omitempty"`
	InputReference     bool     `json:"input_reference,omitempty"`
	InputReferenceMode string   `json:"input_reference_mode,omitempty"`
	EndReference       bool     `json:"end_reference,omitempty"`
	VideoInput         bool     `json:"video_input,omitempty"`
	BuyerRef           bool     `json:"buyer_ref,omitempty"`
}

// GatewayPolicyEnvelope mirrors the coordinator GET /internal/gateway-policy
// payload. The gateway verifies the Ed25519 signature over the domain-separated
// raw JSON policy bytes against its measured runtime_policy.signing_public_keys
// keyring before applying any field.
type GatewayPolicyEnvelope struct {
	PolicyBase64    string `json:"policy_base64"`
	KeyID           string `json:"key_id"`
	SignatureBase64 string `json:"signature_base64"`
}

// RuntimePolicy holds the active, verified Phase 1 gateway policy snapshot in
// RAM. Callers acquire an immutable pointer once per request via Server.policy()
// so a concurrent hot reload never produces torn cross-field reads.
type RuntimePolicy struct {
	Limits                  config.LimitsConfig
	Quotas                  config.QuotasConfig
	Capacity                config.CapacityConfig
	Retry503                config.Retry503Config
	Routing                 config.RoutingConfig
	Timeouts                config.TimeoutsConfig
	WholesaleAccountIDs     []string
	wholesaleSet            map[string]struct{}
	normalizedSharedSlots   map[string]modelSlotRule
	PublicModelIDs          map[string]string
	publicCanonToID         map[string]string
	DemandModelIDs          []string
	demandModelNormSet      map[string]struct{}
	RoutedRateCard          map[string]GatewayPolicyRateCardEntry
	RelayRoutes             []GatewayPolicyRelayRoute
	VideoRelayRoutes        []GatewayPolicyVideoRelayRoute
	Version                 int64
	SHA256                  string
	KeyID                   string
	Source                  string
	GeneratedAt             time.Time
	ExpiresAt               time.Time
	AppliedAt               time.Time
	ClampedFields           []string
	requireRouterUpperBound bool
	routerBackendTimeoutSec int
	hasKeyHashSecret        bool
}

type modelSlotRule struct {
	MaxInFlight           int
	LongPromptTokens      int64
	LongPromptMaxInFlight int
	Exempt                map[string]struct{}
}

func (r modelSlotRule) isLongPrompt(promptTokens int64) bool {
	return r.LongPromptTokens > 0 && promptTokens >= r.LongPromptTokens
}

// RuntimePolicyStatus reports the active runtime policy and poller health for
// GET /admin/policy and POST /admin/policy/reload.
type RuntimePolicyStatus struct {
	Enabled               bool     `json:"enabled"`
	Source                string   `json:"source"`
	Version               int64    `json:"version"`
	SHA256                string   `json:"sha256,omitempty"`
	KeyID                 string   `json:"key_id,omitempty"`
	GeneratedAt           string   `json:"generated_at,omitempty"`
	ExpiresAt             string   `json:"expires_at,omitempty"`
	AppliedAt             string   `json:"applied_at,omitempty"`
	LastCheckedAt         string   `json:"last_checked_at,omitempty"`
	LastError             string   `json:"last_error,omitempty"`
	ClampedFields         []string `json:"clamped_fields,omitempty"`
	ConfiguredKeys        []string `json:"configured_key_ids,omitempty"`
	PollIntervalSec       int      `json:"poll_interval_s"`
	RelayRoutesCount      int      `json:"relay_routes_count,omitempty"`
	VideoRelayRoutesCount int      `json:"video_relay_routes_count,omitempty"`
}

type runtimePolicyPollState struct {
	lastCheckedAt time.Time
	lastError     string
	fetchErrors   uint64
	verifyErrors  uint64
	reloadsOK     uint64
	clampsTotal   uint64
}

type gatewayPolicyDocument struct {
	SchemaVersion    string                                `json:"schema_version"`
	Version          int64                                 `json:"version"`
	GeneratedAt      string                                `json:"generated_at"`
	ExpiresAt        string                                `json:"expires_at,omitempty"`
	Limits           *gatewayPolicyLimits                  `json:"limits,omitempty"`
	Quotas           *gatewayPolicyQuotas                  `json:"quotas,omitempty"`
	Capacity         *gatewayPolicyCapacity                `json:"capacity,omitempty"`
	Retry503         *gatewayPolicyRetry503                `json:"retry_503,omitempty"`
	Routing          *gatewayPolicyRouting                 `json:"routing,omitempty"`
	Timeouts         *gatewayPolicyTimeouts                `json:"timeouts,omitempty"`
	Auth             *gatewayPolicyAuthSection             `json:"auth,omitempty"`
	PublicModelIDs   map[string]string                     `json:"public_model_ids,omitempty"`
	DemandModelIDs   []string                              `json:"demand_model_ids,omitempty"`
	RoutedRateCard   map[string]GatewayPolicyRateCardEntry `json:"routed_rate_card,omitempty"`
	RelayRoutes      []GatewayPolicyRelayRoute             `json:"relay_routes,omitempty"`
	VideoRelayRoutes []GatewayPolicyVideoRelayRoute        `json:"video_relay_routes,omitempty"`
}

type gatewayPolicyModelSharedConcurrency struct {
	MaxInFlight           int      `json:"max_in_flight"`
	LongPromptTokens      *int64   `json:"long_prompt_tokens,omitempty"`
	LongPromptMaxInFlight *int     `json:"long_prompt_max_in_flight,omitempty"`
	ExemptAccountIDs      []string `json:"exempt_account_ids,omitempty"`
}

type gatewayPolicyLimits struct {
	MaxTokensPerRequest          *int64                                         `json:"max_tokens_per_request,omitempty"`
	DemoMaxTokensPerRequest      *int64                                         `json:"demo_max_tokens_per_request,omitempty"`
	MaxFeedbackCommentBytes      *int                                           `json:"max_feedback_comment_bytes,omitempty"`
	MaxFeedbackBodyBytes         *int64                                         `json:"max_feedback_body_bytes,omitempty"`
	FeedbackRequestsPerIPPerHour *int                                           `json:"feedback_requests_per_ip_per_hour,omitempty"`
	RequestBodyBytes             *int64                                         `json:"request_body_bytes,omitempty"`
	ModelMaxOutputTokens         map[string]int64                               `json:"model_max_output_tokens,omitempty"`
	ModelSharedConcurrency       map[string]gatewayPolicyModelSharedConcurrency `json:"model_shared_concurrency,omitempty"`
}

type gatewayPolicyQuotas struct {
	AccountDailyTokens                  *int64 `json:"account_daily_tokens,omitempty"`
	DemoDailyTokensPerIP                *int64 `json:"demo_daily_tokens_per_ip,omitempty"`
	DemoSessionsPerIPPerHour            *int   `json:"demo_sessions_per_ip_per_hour,omitempty"`
	AccountConcurrency                  *int   `json:"account_concurrency,omitempty"`
	WholesaleAccountConcurrency         *int   `json:"wholesale_account_concurrency,omitempty"`
	AccountRequestRatePerSecond         *int   `json:"account_request_rate_per_second,omitempty"`
	DemoConcurrency                     *int   `json:"demo_concurrency,omitempty"`
	SignupAccountsPerIPPerDay           *int   `json:"signup_accounts_per_ip_per_day,omitempty"`
	GitHubSignupAccountsPerIPPerDay     *int   `json:"github_signup_accounts_per_ip_per_day,omitempty"`
	GitHubSignupAccountsPerSubnetPerDay *int   `json:"github_signup_accounts_per_subnet_per_day,omitempty"`
	GitHubSignupGlobalPerDay            *int   `json:"github_signup_global_per_day,omitempty"`
	GoogleSignupAccountsPerIPPerDay     *int   `json:"google_signup_accounts_per_ip_per_day,omitempty"`
	GoogleSignupAccountsPerSubnetPerDay *int   `json:"google_signup_accounts_per_subnet_per_day,omitempty"`
	GoogleSignupGlobalPerDay            *int   `json:"google_signup_global_per_day,omitempty"`
	AppleSignupAccountsPerIPPerDay      *int   `json:"apple_signup_accounts_per_ip_per_day,omitempty"`
	AppleSignupAccountsPerSubnetPerDay  *int   `json:"apple_signup_accounts_per_subnet_per_day,omitempty"`
	AppleSignupGlobalPerDay             *int   `json:"apple_signup_global_per_day,omitempty"`
	EmailSignupAccountsPerIPPerDay      *int   `json:"email_signup_accounts_per_ip_per_day,omitempty"`
	EmailSignupAccountsPerSubnetPerDay  *int   `json:"email_signup_accounts_per_subnet_per_day,omitempty"`
	EmailSignupGlobalPerDay             *int   `json:"email_signup_global_per_day,omitempty"`
	WalletSignupAccountsPerIPPerDay     *int   `json:"wallet_signup_accounts_per_ip_per_day,omitempty"`
	WalletSignupAccountsPerSubnetPerDay *int   `json:"wallet_signup_accounts_per_subnet_per_day,omitempty"`
	WalletSignupGlobalPerDay            *int   `json:"wallet_signup_global_per_day,omitempty"`
	InstantSignupPerSubnetPerDay        *int   `json:"instant_signup_per_subnet_per_day,omitempty"`
	InstantSignupPerEmailPerDay         *int   `json:"instant_signup_per_email_per_day,omitempty"`
	InstantSignupGlobalPerDay           *int   `json:"instant_signup_global_per_day,omitempty"`
	InstantSignupConcurrency            *int   `json:"instant_signup_concurrency,omitempty"`
	InstantSignupRequestRatePerSecond   *int   `json:"instant_signup_request_rate_per_second,omitempty"`
	FreeAccountConcurrency              *int   `json:"free_account_concurrency,omitempty"`
	ReservationMaxAgeHours              *uint  `json:"reservation_max_age_hours,omitempty"`
	IdlessDedupeWindowSeconds           *uint  `json:"idless_dedupe_window_seconds,omitempty"`
}

type gatewayPolicyCapacity struct {
	MonthlyBudgetUSD               *int64 `json:"monthly_budget_usd,omitempty"`
	ReadyProviderDegradedThreshold *int   `json:"ready_provider_degraded_threshold,omitempty"`
	ProjectedCostTier1Percent      *int   `json:"projected_cost_tier1_percent,omitempty"`
	TierCooldownSeconds            *int   `json:"tier_cooldown_seconds,omitempty"`
}

type gatewayPolicyRetry503 struct {
	Enabled                  *bool `json:"enabled,omitempty"`
	RetryNoProviderAvailable *bool `json:"retry_no_provider_available,omitempty"`
	MaxAttempts              *int  `json:"max_attempts,omitempty"`
	BackoffBaseMs            *int  `json:"backoff_base_ms,omitempty"`
	BackoffMaxMs             *int  `json:"backoff_max_ms,omitempty"`
}

type gatewayPolicyRouting struct {
	StickyEnabled *bool `json:"sticky_enabled,omitempty"`
	StickyTTLS    *int  `json:"sticky_ttl_s,omitempty"`
}

type gatewayPolicyTimeouts struct {
	CoordinatorRequestSeconds        *int `json:"coordinator_request_seconds,omitempty"`
	CoordinatorAdmissionSeconds      *int `json:"coordinator_admission_seconds,omitempty"`
	FirstTokenSeconds                *int `json:"first_token_seconds,omitempty"`
	FirstTokenPrefillTokensPerSecond *int `json:"first_token_prefill_tokens_per_second,omitempty"`
	StreamCeilingFloorSeconds        *int `json:"stream_ceiling_floor_seconds,omitempty"`
	StreamCeilingPerTokenMS          *int `json:"stream_ceiling_per_token_ms,omitempty"`
	StreamCeilingMaxSeconds          *int `json:"stream_ceiling_max_seconds,omitempty"`
	FreeStreamMaxSeconds             *int `json:"free_stream_max_seconds,omitempty"`
	NonStreamRequestSeconds          *int `json:"non_stream_request_seconds,omitempty"`
	StreamingIdleMS                  *int `json:"streaming_idle_ms,omitempty"`
	DecodeIdleSharedPrefillMaxMS     *int `json:"decode_idle_shared_prefill_max_ms,omitempty"`
}

type gatewayPolicyAuthSection struct {
	WholesaleAccountIDs *[]string `json:"wholesale_account_ids,omitempty"`
}

func (p *RuntimePolicy) CoordinatorTimeout() time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).CoordinatorTimeout()
}

func (p *RuntimePolicy) CoordinatorHeaderTimeout() time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).CoordinatorHeaderTimeout()
}

func (p *RuntimePolicy) CoordinatorConnectTimeout() time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).CoordinatorConnectTimeout()
}

func (p *RuntimePolicy) CoordinatorAdmissionTimeout() time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).CoordinatorAdmissionTimeout()
}

func (p *RuntimePolicy) FirstTokenTimeout() time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).FirstTokenTimeout()
}

func (p *RuntimePolicy) FirstTokenTimeoutForPrompt(promptTokens int64) time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).FirstTokenTimeoutForPrompt(promptTokens)
}

func (p *RuntimePolicy) PrefillAllowanceSeconds(promptTokens int64) int64 {
	return (config.Config{Timeouts: p.Timeouts}).PrefillAllowanceSeconds(promptTokens)
}

func (p *RuntimePolicy) NonStreamRequestTimeout() time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).NonStreamRequestTimeout()
}

func (p *RuntimePolicy) StreamingIdleTimeout() time.Duration {
	return (config.Config{Timeouts: p.Timeouts}).StreamingIdleTimeout()
}

func (p *RuntimePolicy) IsWholesaleAccount(accountID string) bool {
	if p == nil {
		return false
	}
	trimmed := strings.TrimSpace(accountID)
	if trimmed == "" {
		return false
	}
	_, ok := p.wholesaleSet[trimmed]
	return ok
}

// PublicModelIDFor resolves the clean canonical public model ID for model,
// checking compiled baseline IDs first and then the signed runtime policy overlay.
func (p *RuntimePolicy) PublicModelIDFor(model string) string {
	if p == nil {
		return config.PublicModelIDFor(model)
	}
	return config.PublicModelIDForWithOverlay(model, p.PublicModelIDs, p.publicCanonToID)
}

// NormalizeModelKey resolves model using compiled baseline IDs and the signed
// runtime policy public_model_ids overlay.
func (p *RuntimePolicy) NormalizeModelKey(model string) string {
	if p == nil {
		return config.NormalizeModelKey(model)
	}
	return config.NormalizeModelKeyWithOverlay(model, p.PublicModelIDs)
}

// KnownDemandModelID reports whether model is a compiled baseline demand model
// ID or listed in the signed runtime policy demand_model_ids overlay.
func (p *RuntimePolicy) KnownDemandModelID(model string) bool {
	if p == nil {
		return config.KnownDemandModelID(model)
	}
	return config.KnownDemandModelIDWithOverlay(model, p.demandModelNormSet, p.PublicModelIDs)
}

// CatalogKeyForPublicModelID resolves an exact public model ID (with optional
// leading malibu/) to its canonical catalog key, checking compiled IDs first
// and then the signed runtime policy overlay.
func (p *RuntimePolicy) CatalogKeyForPublicModelID(model string) (string, bool) {
	if key, ok := config.CatalogKeyForPublicModelID(model); ok {
		return key, true
	}
	if p == nil || len(p.PublicModelIDs) == 0 {
		return "", false
	}
	key, ok := p.PublicModelIDs[config.StripMalibuModelPrefix(model)]
	return key, ok
}

func runtimePolicyFromConfig(cfg config.Config) *RuntimePolicy {
	p := &RuntimePolicy{
		Limits:                  cloneLimitsConfig(cfg.Limits),
		Quotas:                  cfg.Quotas,
		Capacity:                cfg.Capacity,
		Retry503:                cfg.Retry503,
		Routing:                 cfg.Routing,
		Timeouts:                cfg.Timeouts,
		WholesaleAccountIDs:     append([]string(nil), cfg.Auth.WholesaleAccountIDs...),
		Source:                  "compose_default",
		requireRouterUpperBound: cfg.RouterBackend.Enabled,
		routerBackendTimeoutSec: cfg.RouterBackend.TimeoutSeconds,
		hasKeyHashSecret:        strings.TrimSpace(cfg.Auth.KeyHashSecret) != "",
	}
	p.rebuildLookups()
	return p
}

func cloneLimitsConfig(in config.LimitsConfig) config.LimitsConfig {
	out := in
	if in.ModelMaxOutputTokens != nil {
		out.ModelMaxOutputTokens = make(map[string]int64, len(in.ModelMaxOutputTokens))
		for k, v := range in.ModelMaxOutputTokens {
			out.ModelMaxOutputTokens[k] = v
		}
	}
	if in.ModelSharedConcurrency != nil {
		out.ModelSharedConcurrency = make(map[string]config.ModelSharedConcurrency, len(in.ModelSharedConcurrency))
		for k, v := range in.ModelSharedConcurrency {
			out.ModelSharedConcurrency[k] = config.ModelSharedConcurrency{
				MaxInFlight:           v.MaxInFlight,
				LongPromptTokens:      v.LongPromptTokens,
				LongPromptMaxInFlight: v.LongPromptMaxInFlight,
				ExemptAccountIDs:      append([]string(nil), v.ExemptAccountIDs...),
			}
		}
	}
	return out
}

func (p *RuntimePolicy) rebuildLookups() {
	p.wholesaleSet = make(map[string]struct{}, len(p.WholesaleAccountIDs))
	for _, id := range p.WholesaleAccountIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			p.wholesaleSet[trimmed] = struct{}{}
		}
	}
	p.normalizedSharedSlots = make(map[string]modelSlotRule, len(p.Limits.ModelSharedConcurrency))
	for k, entry := range p.Limits.ModelSharedConcurrency {
		norm := config.NormalizeModelKeyWithOverlay(strings.TrimSpace(k), p.PublicModelIDs)
		if norm == "" {
			continue
		}
		exempt := make(map[string]struct{}, len(entry.ExemptAccountIDs))
		for _, id := range entry.ExemptAccountIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				exempt[trimmed] = struct{}{}
			}
		}
		p.normalizedSharedSlots[norm] = modelSlotRule{
			MaxInFlight:           entry.MaxInFlight,
			LongPromptTokens:      entry.LongPromptTokens,
			LongPromptMaxInFlight: entry.LongPromptMaxInFlight,
			Exempt:                exempt,
		}
	}
	p.publicCanonToID = make(map[string]string, len(p.PublicModelIDs))
	for pub, canon := range p.PublicModelIDs {
		p.publicCanonToID[canon] = pub
	}
	p.demandModelNormSet = make(map[string]struct{}, len(p.DemandModelIDs))
	for _, id := range p.DemandModelIDs {
		if norm := config.NormalizeModelKeyWithOverlay(id, p.PublicModelIDs); norm != "" {
			p.demandModelNormSet[norm] = struct{}{}
		}
	}
}

func (p *RuntimePolicy) cloneForDerivedMutation() *RuntimePolicy {
	out := *p
	out.Limits = cloneLimitsConfig(p.Limits)
	out.WholesaleAccountIDs = append([]string(nil), p.WholesaleAccountIDs...)
	if len(p.PublicModelIDs) > 0 {
		out.PublicModelIDs = make(map[string]string, len(p.PublicModelIDs))
		for k, v := range p.PublicModelIDs {
			out.PublicModelIDs[k] = v
		}
	} else {
		out.PublicModelIDs = nil
	}
	out.DemandModelIDs = append([]string(nil), p.DemandModelIDs...)
	if len(p.RoutedRateCard) > 0 {
		out.RoutedRateCard = make(map[string]GatewayPolicyRateCardEntry, len(p.RoutedRateCard))
		for k, v := range p.RoutedRateCard {
			out.RoutedRateCard[k] = v
		}
	} else {
		out.RoutedRateCard = nil
	}
	if len(p.RelayRoutes) > 0 {
		out.RelayRoutes = cloneGatewayPolicyRelayRoutes(p.RelayRoutes)
	} else {
		out.RelayRoutes = nil
	}
	if len(p.VideoRelayRoutes) > 0 {
		out.VideoRelayRoutes = cloneGatewayPolicyVideoRelayRoutes(p.VideoRelayRoutes)
	} else {
		out.VideoRelayRoutes = nil
	}
	out.ClampedFields = nil
	out.rebuildLookups()
	return &out
}

func (s *Server) policy() *RuntimePolicy {
	if s == nil {
		return runtimePolicyFromConfig(config.Default())
	}
	if p := s.runtimePolicy.Load(); p != nil {
		return p
	}
	return runtimePolicyFromConfig(s.cfg)
}

func decodeStrictPolicyJSON(raw []byte, dst any) error {
	if err := validateStrictPolicyJSONKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing JSON tokens")
	}
	return nil
}

func validateStrictPolicyJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := scanStrictPolicyJSONValue(dec, false); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON tokens")
		}
		return fmt.Errorf("unexpected trailing JSON tokens: %w", err)
	}
	return nil
}

func scanStrictPolicyJSONValue(dec *json.Decoder, allowMixedCaseKeys bool) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("JSON object key must be a string")
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate JSON field %q", key)
			}
			if !allowMixedCaseKeys && !isASCIILowerPolicySchemaKey(key) {
				return fmt.Errorf("JSON field %q must be canonical lowercase ASCII", key)
			}
			seen[key] = struct{}{}
			// Only direct map entries of model_max_output_tokens and
			// model_shared_concurrency carry caller model IDs that may be mixed case;
			// nested model_shared_concurrency values return to strict lowercase schema keys.
			childMixed := !allowMixedCaseKeys && (key == "model_max_output_tokens" || key == "model_shared_concurrency" || key == "public_model_ids" || key == "routed_rate_card")
			if err := scanStrictPolicyJSONValue(dec, childMixed); err != nil {
				return err
			}
		}
		closing, err := dec.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim('}') {
			return errors.New("invalid JSON object closing delimiter")
		}
	case '[':
		for dec.More() {
			if err := scanStrictPolicyJSONValue(dec, false); err != nil {
				return err
			}
		}
		closing, err := dec.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim(']') {
			return errors.New("invalid JSON array closing delimiter")
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
	return nil
}

func isASCIILowerPolicySchemaKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		b := key[i]
		isLower := b >= 'a' && b <= 'z'
		isDigit := b >= '0' && b <= '9'
		if !isLower && !isDigit && b != '_' {
			return false
		}
	}
	return true
}

func clampInt64Field(name string, src *int64, dst *int64, lo, hi int64, clamped *[]string) error {
	if src == nil {
		return nil
	}
	if *src < 0 {
		return fmt.Errorf("%s must be >= 0", name)
	}
	v := *src
	if v < lo {
		v = lo
		*clamped = append(*clamped, name)
	} else if v > hi {
		v = hi
		*clamped = append(*clamped, name)
	}
	*dst = v
	return nil
}

func clampIntField(name string, src *int, dst *int, lo, hi int, clamped *[]string) error {
	if src == nil {
		return nil
	}
	if *src < 0 {
		return fmt.Errorf("%s must be >= 0", name)
	}
	v := *src
	if v < lo {
		v = lo
		*clamped = append(*clamped, name)
	} else if v > hi {
		v = hi
		*clamped = append(*clamped, name)
	}
	*dst = v
	return nil
}

func clampUintField(name string, src *uint, dst *uint, lo, hi uint, clamped *[]string) {
	if src == nil {
		return
	}
	v := *src
	if v < lo {
		v = lo
		*clamped = append(*clamped, name)
	} else if v > hi {
		v = hi
		*clamped = append(*clamped, name)
	}
	*dst = v
}

// VerifyAndResolveRuntimePolicy verifies a signed coordinator gateway-policy
// envelope against the measured keyring, rejects rollbacks / conflicts / expired
// payloads / unknown or excluded fields, applies hard enclave safety clamps,
// and returns a ready-to-swap immutable *RuntimePolicy inheriting base compose
// values for any omitted Phase 1 fields and retaining all structurally excluded
// security/privacy/RPC settings from base.
func VerifyAndResolveRuntimePolicy(
	env GatewayPolicyEnvelope,
	keyring map[string]ed25519.PublicKey,
	base *RuntimePolicy,
	prev *RuntimePolicy,
	now time.Time,
) (*RuntimePolicy, error) {
	if len(keyring) == 0 {
		return nil, errors.New("runtime_policy keyring is empty")
	}
	if base == nil {
		return nil, errors.New("runtime_policy base compose policy is nil")
	}
	keyID := env.KeyID
	if keyID == "" || strings.TrimSpace(keyID) != keyID {
		return nil, errors.New("gateway policy envelope key_id must be trimmed non-empty")
	}
	pub, ok := keyring[keyID]
	if !ok {
		return nil, fmt.Errorf("gateway policy uses unknown key_id %q", keyID)
	}
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("gateway policy invalid public key size for key_id %q", keyID)
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(env.PolicyBase64)
	if err != nil {
		return nil, fmt.Errorf("gateway policy policy_base64 decode: %w", err)
	}
	if len(raw) == 0 || len(raw) > maxGatewayPolicyDecodedBytes || !utf8.Valid(raw) {
		return nil, errors.New("gateway policy payload must be non-empty UTF-8 within byte limit")
	}
	if base64.StdEncoding.EncodeToString(raw) != env.PolicyBase64 {
		return nil, errors.New("gateway policy policy_base64 must be canonical base64")
	}
	sigBytes, err := base64.StdEncoding.Strict().DecodeString(env.SignatureBase64)
	if err != nil || len(sigBytes) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(sigBytes) != env.SignatureBase64 {
		return nil, errors.New("gateway policy signature_base64 must be canonical Ed25519 signature")
	}

	signed := make([]byte, 0, len(GatewayPolicySignatureDomain)+len(raw))
	signed = append(signed, GatewayPolicySignatureDomain...)
	signed = append(signed, raw...)
	if !ed25519.Verify(pub, signed, sigBytes) {
		return nil, errors.New("gateway policy signature verification failed")
	}

	var doc gatewayPolicyDocument
	if err := decodeStrictPolicyJSON(raw, &doc); err != nil {
		return nil, fmt.Errorf("gateway policy document decode: %w", err)
	}
	if doc.SchemaVersion != GatewayPolicySchemaV1 {
		return nil, fmt.Errorf("gateway policy schema_version %q != %q", doc.SchemaVersion, GatewayPolicySchemaV1)
	}
	if doc.Version <= 0 {
		return nil, errors.New("gateway policy version must be > 0")
	}
	genAt, err := time.Parse(time.RFC3339, strings.TrimSpace(doc.GeneratedAt))
	if err != nil {
		return nil, fmt.Errorf("gateway policy generated_at must be RFC3339: %w", err)
	}
	if genAt.UTC().After(now.UTC().Add(gatewayPolicyMaxFutureSkew)) {
		return nil, fmt.Errorf("gateway policy generated_at %s exceeds future skew tolerance", genAt.UTC().Format(time.RFC3339))
	}
	var expAt time.Time
	if expRaw := strings.TrimSpace(doc.ExpiresAt); expRaw != "" {
		expAt, err = time.Parse(time.RFC3339, expRaw)
		if err != nil {
			return nil, fmt.Errorf("gateway policy expires_at must be RFC3339: %w", err)
		}
		if !expAt.UTC().After(genAt.UTC()) {
			return nil, errors.New("gateway policy expires_at must be after generated_at")
		}
		if now.UTC().After(expAt.UTC()) {
			return nil, fmt.Errorf("gateway policy expired at %s", expAt.UTC().Format(time.RFC3339))
		}
	}

	sum := sha256.Sum256(raw)
	sumHex := hex.EncodeToString(sum[:])
	if prev != nil && prev.Version > 0 {
		if doc.Version < prev.Version {
			return nil, fmt.Errorf("gateway policy version rollback: got %d < active %d", doc.Version, prev.Version)
		}
		if doc.Version == prev.Version && sumHex != prev.SHA256 {
			return nil, fmt.Errorf("gateway policy version conflict: version %d sha256 %s != active %s", doc.Version, sumHex, prev.SHA256)
		}
	}

	next := base.cloneForDerivedMutation()
	var clamped []string

	// Resolve public_model_ids / routed_rate_card / relay_routes before limits
	// so per-model limits normalize using the new overlay.
	if err := applyPolicyModels(&doc, next); err != nil {
		return nil, err
	}
	if err := applyPolicyLimits(doc.Limits, next, &clamped); err != nil {
		return nil, err
	}
	if err := applyPolicyQuotas(doc.Quotas, next, &clamped); err != nil {
		return nil, err
	}
	if err := applyPolicyCapacity(doc.Capacity, next, &clamped); err != nil {
		return nil, err
	}
	if err := applyPolicyRetry503(doc.Retry503, next, &clamped); err != nil {
		return nil, err
	}
	if err := applyPolicyRouting(doc.Routing, next, &clamped); err != nil {
		return nil, err
	}
	if err := applyPolicyTimeouts(doc.Timeouts, next, &clamped); err != nil {
		return nil, err
	}
	if err := applyPolicyAuth(doc.Auth, next); err != nil {
		return nil, err
	}
	if err := validateResolvedRuntimePolicy(next, base); err != nil {
		return nil, err
	}

	if len(clamped) > 0 {
		sort.Strings(clamped)
		deduped := clamped[:0]
		for _, field := range clamped {
			if len(deduped) == 0 || deduped[len(deduped)-1] != field {
				deduped = append(deduped, field)
			}
		}
		clamped = deduped
	}
	next.Version = doc.Version
	next.SHA256 = sumHex
	next.KeyID = keyID
	next.Source = "signed_coordinator"
	next.GeneratedAt = genAt.UTC()
	next.ExpiresAt = expAt.UTC()
	next.AppliedAt = now.UTC()
	next.ClampedFields = clamped
	next.rebuildLookups()
	return next, nil
}

func applyPolicyLimits(l *gatewayPolicyLimits, next *RuntimePolicy, clamped *[]string) error {
	if l == nil {
		return nil
	}
	for _, pair := range []struct {
		name string
		src  *int64
		dst  *int64
		lo   int64
		hi   int64
	}{
		{"limits.max_tokens_per_request", l.MaxTokensPerRequest, &next.Limits.MaxTokensPerRequest, 1, 10_000_000},
		{"limits.demo_max_tokens_per_request", l.DemoMaxTokensPerRequest, &next.Limits.DemoMaxTokensPerRequest, 1, 1_000_000},
		{"limits.request_body_bytes", l.RequestBodyBytes, &next.Limits.RequestBodyBytes, 1024, 64 << 20},
		{"limits.max_feedback_body_bytes", l.MaxFeedbackBodyBytes, &next.Limits.MaxFeedbackBodyBytes, 256, 1 << 20},
	} {
		if err := clampInt64Field(pair.name, pair.src, pair.dst, pair.lo, pair.hi, clamped); err != nil {
			return err
		}
	}
	if err := clampIntField("limits.max_feedback_comment_bytes", l.MaxFeedbackCommentBytes, &next.Limits.MaxFeedbackCommentBytes, 1, int(next.Limits.MaxFeedbackBodyBytes), clamped); err != nil {
		return err
	}
	if int64(next.Limits.MaxFeedbackCommentBytes) > next.Limits.MaxFeedbackBodyBytes {
		next.Limits.MaxFeedbackCommentBytes = int(next.Limits.MaxFeedbackBodyBytes)
		*clamped = append(*clamped, "limits.max_feedback_comment_bytes")
	}
	if err := clampIntField("limits.feedback_requests_per_ip_per_hour", l.FeedbackRequestsPerIPPerHour, &next.Limits.FeedbackRequestsPerIPPerHour, 1, 100_000, clamped); err != nil {
		return err
	}
	if l.ModelMaxOutputTokens != nil {
		if len(l.ModelMaxOutputTokens) > maxGatewayPolicyMapEntries {
			return fmt.Errorf("limits.model_max_output_tokens exceeds %d entries", maxGatewayPolicyMapEntries)
		}
		seen := make(map[string]string, len(l.ModelMaxOutputTokens))
		replaced := make(map[string]int64, len(l.ModelMaxOutputTokens))
		for rawKey, val := range l.ModelMaxOutputTokens {
			norm := config.NormalizeModelKeyWithOverlay(strings.TrimSpace(rawKey), next.PublicModelIDs)
			if norm == "" {
				return fmt.Errorf("limits.model_max_output_tokens contains empty model key %q", rawKey)
			}
			if prevKey, dup := seen[norm]; dup {
				return fmt.Errorf("limits.model_max_output_tokens normalized collision between %q and %q", prevKey, rawKey)
			}
			seen[norm] = rawKey
			if val <= 0 {
				return fmt.Errorf("limits.model_max_output_tokens[%q] must be > 0", rawKey)
			}
			if val > config.ModelMaxOutputTokensCeiling {
				val = config.ModelMaxOutputTokensCeiling
				*clamped = append(*clamped, "limits.model_max_output_tokens")
			}
			replaced[norm] = val
		}
		next.Limits.ModelMaxOutputTokens = replaced
	}
	if l.ModelSharedConcurrency != nil {
		if len(l.ModelSharedConcurrency) > maxGatewayPolicyMapEntries {
			return fmt.Errorf("limits.model_shared_concurrency exceeds %d entries", maxGatewayPolicyMapEntries)
		}
		seen := make(map[string]string, len(l.ModelSharedConcurrency))
		replaced := make(map[string]config.ModelSharedConcurrency, len(l.ModelSharedConcurrency))
		base := make(map[string]config.ModelSharedConcurrency, len(next.Limits.ModelSharedConcurrency))
		for k, v := range next.Limits.ModelSharedConcurrency {
			base[config.NormalizeModelKeyWithOverlay(k, next.PublicModelIDs)] = v
		}
		for rawKey, entry := range l.ModelSharedConcurrency {
			norm := config.NormalizeModelKeyWithOverlay(strings.TrimSpace(rawKey), next.PublicModelIDs)
			if norm == "" {
				return fmt.Errorf("limits.model_shared_concurrency contains empty model key %q", rawKey)
			}
			if prevKey, dup := seen[norm]; dup {
				return fmt.Errorf("limits.model_shared_concurrency normalized collision between %q and %q", prevKey, rawKey)
			}
			seen[norm] = rawKey
			if entry.MaxInFlight <= 0 {
				return fmt.Errorf("limits.model_shared_concurrency[%q].max_in_flight must be > 0", rawKey)
			}
			maxInFlight := entry.MaxInFlight
			if maxInFlight > 1024 {
				maxInFlight = 1024
				*clamped = append(*clamped, "limits.model_shared_concurrency")
			}
			if len(entry.ExemptAccountIDs) > maxGatewayPolicyMapEntries {
				return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids exceeds %d entries", rawKey, maxGatewayPolicyMapEntries)
			}
			seenIDs := make(map[string]struct{}, len(entry.ExemptAccountIDs))
			exempt := make([]string, 0, len(entry.ExemptAccountIDs))
			for idx, id := range entry.ExemptAccountIDs {
				trimmed := strings.TrimSpace(id)
				if trimmed == "" || trimmed != id || strings.HasPrefix(trimmed, "demo:") {
					return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids[%d] invalid account ID", rawKey, idx)
				}
				if _, dup := seenIDs[trimmed]; dup {
					return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids duplicates %q", rawKey, trimmed)
				}
				seenIDs[trimmed] = struct{}{}
				exempt = append(exempt, trimmed)
			}
			longTokens, longMax, err := resolvePolicyLongPrompt(entry, base[norm])
			if err != nil {
				return fmt.Errorf("limits.model_shared_concurrency[%q].%w", rawKey, err)
			}
			if longMax > maxInFlight {
				longMax = maxInFlight
				*clamped = append(*clamped, "limits.model_shared_concurrency")
			}
			replaced[norm] = config.ModelSharedConcurrency{
				MaxInFlight:           maxInFlight,
				LongPromptTokens:      longTokens,
				LongPromptMaxInFlight: longMax,
				ExemptAccountIDs:      exempt,
			}
		}
		next.Limits.ModelSharedConcurrency = replaced
	}
	return nil
}

// resolvePolicyLongPrompt fills an omitted long-prompt field from the measured
// entry for the same model, so a policy written before the fields existed keeps
// the limit. An explicit 0 in either field turns the limit off.
func resolvePolicyLongPrompt(entry gatewayPolicyModelSharedConcurrency, base config.ModelSharedConcurrency) (int64, int, error) {
	tokens, maxInFlight := base.LongPromptTokens, base.LongPromptMaxInFlight
	if entry.LongPromptTokens != nil {
		tokens = *entry.LongPromptTokens
	}
	if entry.LongPromptMaxInFlight != nil {
		maxInFlight = *entry.LongPromptMaxInFlight
	}
	if tokens < 0 || maxInFlight < 0 {
		return 0, 0, errors.New("long_prompt_tokens and long_prompt_max_in_flight must be >= 0")
	}
	if entry.LongPromptMaxInFlight != nil && maxInFlight > entry.MaxInFlight {
		return 0, 0, errors.New("long_prompt_max_in_flight must be <= max_in_flight")
	}
	if tokens == 0 || maxInFlight == 0 {
		off := (entry.LongPromptTokens != nil && *entry.LongPromptTokens == 0) ||
			(entry.LongPromptMaxInFlight != nil && *entry.LongPromptMaxInFlight == 0)
		if !off && (tokens > 0 || maxInFlight > 0) {
			return 0, 0, errors.New("long_prompt_tokens and long_prompt_max_in_flight must be set together")
		}
		return 0, 0, nil
	}
	return tokens, maxInFlight, nil
}

func applyPolicyQuotas(q *gatewayPolicyQuotas, next *RuntimePolicy, clamped *[]string) error {
	if q == nil {
		return nil
	}
	if err := clampInt64Field("quotas.account_daily_tokens", q.AccountDailyTokens, &next.Quotas.AccountDailyTokens, 1, 1_000_000_000, clamped); err != nil {
		return err
	}
	if err := clampInt64Field("quotas.demo_daily_tokens_per_ip", q.DemoDailyTokensPerIP, &next.Quotas.DemoDailyTokensPerIP, 1, 100_000_000, clamped); err != nil {
		return err
	}
	for _, pair := range []struct {
		name string
		src  *int
		dst  *int
		lo   int
		hi   int
	}{
		{"quotas.demo_sessions_per_ip_per_hour", q.DemoSessionsPerIPPerHour, &next.Quotas.DemoSessionsPerIPPerHour, 1, 10_000},
		{"quotas.account_concurrency", q.AccountConcurrency, &next.Quotas.AccountConcurrency, 1, 4096},
		{"quotas.wholesale_account_concurrency", q.WholesaleAccountConcurrency, &next.Quotas.WholesaleAccountConcurrency, 0, 8192},
		{"quotas.account_request_rate_per_second", q.AccountRequestRatePerSecond, &next.Quotas.AccountRequestRatePerSecond, 1, 10_000},
		{"quotas.demo_concurrency", q.DemoConcurrency, &next.Quotas.DemoConcurrency, 1, 1024},
		{"quotas.signup_accounts_per_ip_per_day", q.SignupAccountsPerIPPerDay, &next.Quotas.SignupAccountsPerIPPerDay, 1, 10_000},
		{"quotas.github_signup_accounts_per_ip_per_day", q.GitHubSignupAccountsPerIPPerDay, &next.Quotas.GitHubSignupAccountsPerIPPerDay, 1, 10_000},
		{"quotas.github_signup_accounts_per_subnet_per_day", q.GitHubSignupAccountsPerSubnetPerDay, &next.Quotas.GitHubSignupAccountsPerSubnetPerDay, 1, 100_000},
		{"quotas.github_signup_global_per_day", q.GitHubSignupGlobalPerDay, &next.Quotas.GitHubSignupGlobalPerDay, 1, 1_000_000},
		{"quotas.google_signup_accounts_per_ip_per_day", q.GoogleSignupAccountsPerIPPerDay, &next.Quotas.GoogleSignupAccountsPerIPPerDay, 1, 10_000},
		{"quotas.google_signup_accounts_per_subnet_per_day", q.GoogleSignupAccountsPerSubnetPerDay, &next.Quotas.GoogleSignupAccountsPerSubnetPerDay, 1, 100_000},
		{"quotas.google_signup_global_per_day", q.GoogleSignupGlobalPerDay, &next.Quotas.GoogleSignupGlobalPerDay, 1, 1_000_000},
		{"quotas.apple_signup_accounts_per_ip_per_day", q.AppleSignupAccountsPerIPPerDay, &next.Quotas.AppleSignupAccountsPerIPPerDay, 1, 10_000},
		{"quotas.apple_signup_accounts_per_subnet_per_day", q.AppleSignupAccountsPerSubnetPerDay, &next.Quotas.AppleSignupAccountsPerSubnetPerDay, 1, 100_000},
		{"quotas.apple_signup_global_per_day", q.AppleSignupGlobalPerDay, &next.Quotas.AppleSignupGlobalPerDay, 1, 1_000_000},
		{"quotas.email_signup_accounts_per_ip_per_day", q.EmailSignupAccountsPerIPPerDay, &next.Quotas.EmailSignupAccountsPerIPPerDay, 1, 10_000},
		{"quotas.email_signup_accounts_per_subnet_per_day", q.EmailSignupAccountsPerSubnetPerDay, &next.Quotas.EmailSignupAccountsPerSubnetPerDay, 1, 100_000},
		{"quotas.email_signup_global_per_day", q.EmailSignupGlobalPerDay, &next.Quotas.EmailSignupGlobalPerDay, 1, 1_000_000},
		{"quotas.wallet_signup_accounts_per_ip_per_day", q.WalletSignupAccountsPerIPPerDay, &next.Quotas.WalletSignupAccountsPerIPPerDay, 1, 10_000},
		{"quotas.wallet_signup_accounts_per_subnet_per_day", q.WalletSignupAccountsPerSubnetPerDay, &next.Quotas.WalletSignupAccountsPerSubnetPerDay, 1, 100_000},
		{"quotas.wallet_signup_global_per_day", q.WalletSignupGlobalPerDay, &next.Quotas.WalletSignupGlobalPerDay, 1, 1_000_000},
		{"quotas.instant_signup_per_subnet_per_day", q.InstantSignupPerSubnetPerDay, &next.Quotas.InstantSignupPerSubnetPerDay, 1, 100_000},
		{"quotas.instant_signup_per_email_per_day", q.InstantSignupPerEmailPerDay, &next.Quotas.InstantSignupPerEmailPerDay, 1, 10_000},
		{"quotas.instant_signup_global_per_day", q.InstantSignupGlobalPerDay, &next.Quotas.InstantSignupGlobalPerDay, 1, 1_000_000},
		{"quotas.instant_signup_concurrency", q.InstantSignupConcurrency, &next.Quotas.InstantSignupConcurrency, 1, 1024},
		{"quotas.instant_signup_request_rate_per_second", q.InstantSignupRequestRatePerSecond, &next.Quotas.InstantSignupRequestRatePerSecond, 1, 10_000},
		{"quotas.free_account_concurrency", q.FreeAccountConcurrency, &next.Quotas.FreeAccountConcurrency, 0, 4096},
	} {
		if err := clampIntField(pair.name, pair.src, pair.dst, pair.lo, pair.hi, clamped); err != nil {
			return err
		}
	}
	clampUintField("quotas.reservation_max_age_hours", q.ReservationMaxAgeHours, &next.Quotas.ReservationMaxAgeHours, 2, 168, clamped)
	clampUintField("quotas.idless_dedupe_window_seconds", q.IdlessDedupeWindowSeconds, &next.Quotas.IdlessDedupeWindowSeconds, 0, 3600, clamped)
	return nil
}

func applyPolicyCapacity(c *gatewayPolicyCapacity, next *RuntimePolicy, clamped *[]string) error {
	if c == nil {
		return nil
	}
	if err := clampInt64Field("capacity.monthly_budget_usd", c.MonthlyBudgetUSD, &next.Capacity.MonthlyBudgetUSD, 1, 100_000_000, clamped); err != nil {
		return err
	}
	for _, pair := range []struct {
		name string
		src  *int
		dst  *int
		lo   int
		hi   int
	}{
		{"capacity.ready_provider_degraded_threshold", c.ReadyProviderDegradedThreshold, &next.Capacity.ReadyProviderDegradedThreshold, 1, 1024},
		{"capacity.projected_cost_tier1_percent", c.ProjectedCostTier1Percent, &next.Capacity.ProjectedCostTier1Percent, 1, 100},
		{"capacity.tier_cooldown_seconds", c.TierCooldownSeconds, &next.Capacity.TierCooldownSeconds, 1, 86_400},
	} {
		if err := clampIntField(pair.name, pair.src, pair.dst, pair.lo, pair.hi, clamped); err != nil {
			return err
		}
	}
	return nil
}

func applyPolicyRetry503(r *gatewayPolicyRetry503, next *RuntimePolicy, clamped *[]string) error {
	if r == nil {
		return nil
	}
	if r.Enabled != nil {
		next.Retry503.Enabled = *r.Enabled
	}
	if r.RetryNoProviderAvailable != nil {
		next.Retry503.RetryNoProviderAvailable = *r.RetryNoProviderAvailable
	}
	if err := clampIntField("retry_503.max_attempts", r.MaxAttempts, &next.Retry503.MaxAttempts, 1, 16, clamped); err != nil {
		return err
	}
	if err := clampIntField("retry_503.backoff_base_ms", r.BackoffBaseMs, &next.Retry503.BackoffBaseMs, 0, 30_000, clamped); err != nil {
		return err
	}
	if err := clampIntField("retry_503.backoff_max_ms", r.BackoffMaxMs, &next.Retry503.BackoffMaxMs, next.Retry503.BackoffBaseMs, 60_000, clamped); err != nil {
		return err
	}
	if next.Retry503.BackoffMaxMs < next.Retry503.BackoffBaseMs {
		next.Retry503.BackoffMaxMs = next.Retry503.BackoffBaseMs
		*clamped = append(*clamped, "retry_503.backoff_max_ms")
	}
	return nil
}

func applyPolicyRouting(rt *gatewayPolicyRouting, next *RuntimePolicy, clamped *[]string) error {
	if rt == nil {
		return nil
	}
	if rt.StickyEnabled != nil {
		next.Routing.StickyEnabled = *rt.StickyEnabled
	}
	if err := clampIntField("routing.sticky_ttl_s", rt.StickyTTLS, &next.Routing.StickyTTLS, 1, 86_400, clamped); err != nil {
		return err
	}
	return nil
}

func applyPolicyTimeouts(t *gatewayPolicyTimeouts, next *RuntimePolicy, clamped *[]string) error {
	if t == nil {
		return nil
	}
	for _, pair := range []struct {
		name string
		src  *int
		dst  *int
		lo   int
		hi   int
	}{
		{"timeouts.coordinator_request_seconds", t.CoordinatorRequestSeconds, &next.Timeouts.CoordinatorRequestSeconds, 1, 7200},
		{"timeouts.coordinator_admission_seconds", t.CoordinatorAdmissionSeconds, &next.Timeouts.CoordinatorAdmissionSeconds, 1, 600},
		{"timeouts.first_token_seconds", t.FirstTokenSeconds, &next.Timeouts.FirstTokenSeconds, 0, 1800},
		{"timeouts.first_token_prefill_tokens_per_second", t.FirstTokenPrefillTokensPerSecond, &next.Timeouts.FirstTokenPrefillTokensPerSecond, 0, 100_000},
		{"timeouts.stream_ceiling_floor_seconds", t.StreamCeilingFloorSeconds, &next.Timeouts.StreamCeilingFloorSeconds, 1, 3600},
		{"timeouts.stream_ceiling_per_token_ms", t.StreamCeilingPerTokenMS, &next.Timeouts.StreamCeilingPerTokenMS, 1, 10_000},
		{"timeouts.stream_ceiling_max_seconds", t.StreamCeilingMaxSeconds, &next.Timeouts.StreamCeilingMaxSeconds, 1, 10_740},
		{"timeouts.free_stream_max_seconds", t.FreeStreamMaxSeconds, &next.Timeouts.FreeStreamMaxSeconds, 0, 3600},
		{"timeouts.non_stream_request_seconds", t.NonStreamRequestSeconds, &next.Timeouts.NonStreamRequestSeconds, 0, 7200},
		{"timeouts.streaming_idle_ms", t.StreamingIdleMS, &next.Timeouts.StreamingIdleMS, 100, 600_000},
		{"timeouts.decode_idle_shared_prefill_max_ms", t.DecodeIdleSharedPrefillMaxMS, &next.Timeouts.DecodeIdleSharedPrefillMaxMS, 0, 600_000},
	} {
		if err := clampIntField(pair.name, pair.src, pair.dst, pair.lo, pair.hi, clamped); err != nil {
			return err
		}
	}
	return nil
}

func applyPolicyAuth(a *gatewayPolicyAuthSection, next *RuntimePolicy) error {
	if a == nil || a.WholesaleAccountIDs == nil {
		return nil
	}
	if len(*a.WholesaleAccountIDs) > maxGatewayPolicyMapEntries {
		return fmt.Errorf("auth.wholesale_account_ids exceeds %d entries", maxGatewayPolicyMapEntries)
	}
	if err := config.ValidateWholesaleAccountIDs(*a.WholesaleAccountIDs); err != nil {
		return err
	}
	copied := make([]string, 0, len(*a.WholesaleAccountIDs))
	for i, id := range *a.WholesaleAccountIDs {
		if strings.TrimSpace(id) != id {
			return fmt.Errorf("auth.wholesale_account_ids[%d] must not have leading or trailing whitespace", i)
		}
		copied = append(copied, id)
	}
	next.WholesaleAccountIDs = copied
	return nil
}

func applyPolicyModels(doc *gatewayPolicyDocument, next *RuntimePolicy) error {
	if doc.PublicModelIDs != nil {
		if len(doc.PublicModelIDs) > maxGatewayPolicyMapEntries {
			return fmt.Errorf("public_model_ids exceeds %d entries", maxGatewayPolicyMapEntries)
		}
		pubMap := make(map[string]string, len(doc.PublicModelIDs))
		seenCanon := make(map[string]string, len(doc.PublicModelIDs))
		for pub, canon := range doc.PublicModelIDs {
			if !gatewayPolicyPublicIDPattern.MatchString(pub) || pub == "default" || config.IsPoolModelID(pub) || strings.HasPrefix(pub, "malibu/") {
				return fmt.Errorf("public_model_ids: invalid public model id %q", pub)
			}
			if !gatewayPolicyCanonicalKeyPattern.MatchString(canon) || canon == "default" || config.IsPoolModelID(canon) || strings.HasPrefix(canon, "malibu/") {
				return fmt.Errorf("public_model_ids[%q]: invalid canonical key %q", pub, canon)
			}
			if config.HasCompiledPublicModelID(pub) || config.NormalizeModelKey(pub) != pub || config.PublicModelIDFor(canon) != "" {
				return fmt.Errorf("public_model_ids[%q]: cannot override existing compiled/signed native key", pub)
			}
			if prevPub, dup := seenCanon[canon]; dup {
				return fmt.Errorf("public_model_ids: canonical key %q mapped by both %q and %q", canon, prevPub, pub)
			}
			if _, isPub := doc.PublicModelIDs[canon]; isPub {
				return fmt.Errorf("public_model_ids[%q]: chaining canonical key %q to another public_model_id is forbidden", pub, canon)
			}
			seenCanon[canon] = pub
			pubMap[pub] = canon
		}
		next.PublicModelIDs = pubMap
	}
	if doc.DemandModelIDs != nil {
		if len(doc.DemandModelIDs) > maxGatewayPolicyMapEntries {
			return fmt.Errorf("demand_model_ids exceeds %d entries", maxGatewayPolicyMapEntries)
		}
		seenDemand := make(map[string]struct{}, len(doc.DemandModelIDs))
		demandList := make([]string, 0, len(doc.DemandModelIDs))
		for idx, id := range doc.DemandModelIDs {
			if !gatewayPolicyCanonicalKeyPattern.MatchString(id) || id == "default" || config.IsPoolModelID(id) {
				return fmt.Errorf("demand_model_ids[%d]: invalid model id %q", idx, id)
			}
			if _, dup := seenDemand[id]; dup {
				return fmt.Errorf("demand_model_ids duplicates %q", id)
			}
			seenDemand[id] = struct{}{}
			demandList = append(demandList, id)
		}
		next.DemandModelIDs = demandList
	}
	if err := validateGatewayPolicyRoutedRateCard(doc.RoutedRateCard, next.PublicModelIDs); err != nil {
		return err
	}
	if doc.RoutedRateCard != nil {
		copied := make(map[string]GatewayPolicyRateCardEntry, len(doc.RoutedRateCard))
		for model, entry := range doc.RoutedRateCard {
			p := *entry.PromptCreditsPerMtok
			c := *entry.PromptCacheHitCreditsPerMtok
			o := *entry.CompletionCreditsPerMtok
			copied[model] = GatewayPolicyRateCardEntry{
				PromptCreditsPerMtok:         &p,
				PromptCacheHitCreditsPerMtok: &c,
				CompletionCreditsPerMtok:     &o,
			}
		}
		next.RoutedRateCard = copied
	}
	if err := validateGatewayPolicyRelayRoutes(doc.RelayRoutes, next.PublicModelIDs, doc.RoutedRateCard); err != nil {
		return err
	}
	if doc.RelayRoutes != nil {
		next.RelayRoutes = cloneGatewayPolicyRelayRoutes(doc.RelayRoutes)
	}
	if err := validateGatewayPolicyVideoRelayRoutes(doc.VideoRelayRoutes, doc.RelayRoutes, next.PublicModelIDs); err != nil {
		return err
	}
	if doc.VideoRelayRoutes != nil {
		next.VideoRelayRoutes = cloneGatewayPolicyVideoRelayRoutes(doc.VideoRelayRoutes)
	}
	return nil
}

func validateGatewayPolicyRoutedRateCard(card map[string]GatewayPolicyRateCardEntry, pubIDs map[string]string) error {
	if len(card) == 0 {
		return nil
	}
	if len(card) > maxGatewayPolicyMapEntries {
		return fmt.Errorf("routed_rate_card exceeds %d entries", maxGatewayPolicyMapEntries)
	}
	seenNorm := make(map[string]string, len(card))
	for model, entry := range card {
		if !gatewayPolicyRoutedKeyPattern.MatchString(model) || model == "default" || strings.HasPrefix(model, "malibu/") || config.IsPoolModelID(model) {
			return fmt.Errorf("routed_rate_card: invalid model key %q", model)
		}
		norm := config.NormalizeModelKeyWithOverlay(model, pubIDs)
		if norm == "" || norm != model {
			return fmt.Errorf("routed_rate_card: model key %q must be canonical (normalizes to %q)", model, norm)
		}
		if prevKey, dup := seenNorm[norm]; dup {
			return fmt.Errorf("routed_rate_card: normalized collision between %q and %q", prevKey, model)
		}
		seenNorm[norm] = model
		if entry.PromptCreditsPerMtok == nil || entry.PromptCacheHitCreditsPerMtok == nil || entry.CompletionCreditsPerMtok == nil {
			return fmt.Errorf("routed_rate_card[%q]: prompt_credits_per_mtok, prompt_cache_hit_credits_per_mtok, and completion_credits_per_mtok are all required", model)
		}
		prompt := *entry.PromptCreditsPerMtok
		cache := *entry.PromptCacheHitCreditsPerMtok
		completion := *entry.CompletionCreditsPerMtok
		if prompt < 0 || cache < 0 || completion < 0 {
			return fmt.Errorf("routed_rate_card[%q]: rates must be >= 0", model)
		}
		if cache > prompt {
			return fmt.Errorf("routed_rate_card[%q]: prompt_cache_hit_credits_per_mtok (%d) must be <= prompt_credits_per_mtok (%d)", model, cache, prompt)
		}
	}
	return nil
}

func hasUnsafePolicyText(s string, allowSpace bool) bool {
	if strings.Contains(s, "@@") || strings.ContainsAny(s, "!&*\\") {
		return true
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b > 0x7e {
			return true
		}
		if !allowSpace && b == ' ' {
			return true
		}
	}
	return false
}

func validateGatewayPolicyRelayRoutes(routes []GatewayPolicyRelayRoute, pubIDs map[string]string, routedCard map[string]GatewayPolicyRateCardEntry) error {
	if len(routes) == 0 {
		return nil
	}
	if len(routes) > maxGatewayPolicyMapEntries {
		return fmt.Errorf("relay_routes exceeds %d entries", maxGatewayPolicyMapEntries)
	}
	seenExact := make(map[string]string, len(routes)*2)
	seenNorm := make(map[string]string, len(routes)*2)
	for i, r := range routes {
		if !gatewayPolicyRoutedKeyPattern.MatchString(r.ID) || r.ID == "default" || strings.HasPrefix(r.ID, "malibu/") || config.IsPoolModelID(r.ID) || hasUnsafePolicyText(r.ID, false) {
			return fmt.Errorf("relay_routes[%d].id %q is invalid", i, r.ID)
		}
		norm := config.NormalizeModelKeyWithOverlay(r.ID, pubIDs)
		if norm == "" || norm != r.ID || norm == "default" || config.IsPoolModelID(norm) {
			return fmt.Errorf("relay_routes[%d].id %q must be canonical (normalizes to %q)", i, r.ID, norm)
		}
		rate, hasRate := routedCard[r.ID]
		if !hasRate || rate.PromptCreditsPerMtok == nil || rate.CompletionCreditsPerMtok == nil || *rate.PromptCreditsPerMtok <= 0 || *rate.CompletionCreditsPerMtok <= 0 {
			return fmt.Errorf("relay_routes[%d].id %q requires a positive routed_rate_card row", i, r.ID)
		}
		if prev, dup := seenExact[strings.ToLower(r.ID)]; dup {
			return fmt.Errorf("relay_routes[%d].id %q duplicates %q", i, r.ID, prev)
		}
		if prev, dup := seenNorm[norm]; dup {
			return fmt.Errorf("relay_routes[%d].id %q collides with %q under normalization", i, r.ID, prev)
		}
		seenExact[strings.ToLower(r.ID)] = r.ID
		seenNorm[norm] = r.ID
		upID := strings.TrimSpace(r.UpstreamID)
		if upID == "" || upID != r.UpstreamID || len(upID) > gatewayPolicyMaxRelayStringLen || hasUnsafePolicyText(upID, false) {
			return fmt.Errorf("relay_routes[%d].upstream_id %q is invalid", i, r.UpstreamID)
		}
		if _, ok := allowedGatewayPolicyRelayPaths[r.RelayPath]; !ok {
			return fmt.Errorf("relay_routes[%d].relay_path %q is not in allowlist", i, r.RelayPath)
		}
		if len(r.OwnedBy) > gatewayPolicyMaxOwnedByLen || strings.TrimSpace(r.OwnedBy) != r.OwnedBy || hasUnsafePolicyText(r.OwnedBy, true) {
			return fmt.Errorf("relay_routes[%d].owned_by %q is invalid", i, r.OwnedBy)
		}
		if r.MaxOutputTokens < 1 || r.MaxOutputTokens > config.ModelMaxOutputTokensCeiling {
			return fmt.Errorf("relay_routes[%d].max_output_tokens must be in 1..%d", i, config.ModelMaxOutputTokensCeiling)
		}
		if r.ContextWindow < 1 || r.ContextWindow > gatewayPolicyMaxContextWindow {
			return fmt.Errorf("relay_routes[%d].context_window must be in 1..%d", i, gatewayPolicyMaxContextWindow)
		}
		if r.CreatedAt < 0 {
			return fmt.Errorf("relay_routes[%d].created_at must be >= 0", i)
		}
		if r.HeaderTimeoutSeconds < 0 || r.HeaderTimeoutSeconds > gatewayPolicyMaxHeaderTimeoutSec {
			return fmt.Errorf("relay_routes[%d].header_timeout_s must be in 0..%d", i, gatewayPolicyMaxHeaderTimeoutSec)
		}
		if r.ReasoningField != "" && r.ReasoningField != "reasoning_content" {
			return fmt.Errorf("relay_routes[%d].reasoning_field %q is invalid", i, r.ReasoningField)
		}
		if len(r.SupportedReasoningEfforts) > gatewayPolicyMaxRelayEfforts {
			return fmt.Errorf("relay_routes[%d].supported_reasoning_efforts exceeds %d entries", i, gatewayPolicyMaxRelayEfforts)
		}
		supportedSet := make(map[string]struct{}, len(r.SupportedReasoningEfforts))
		for j, eff := range r.SupportedReasoningEfforts {
			if eff != strings.ToLower(strings.TrimSpace(eff)) || !config.ValidReasoningEffortValue(eff) {
				return fmt.Errorf("relay_routes[%d].supported_reasoning_efforts[%d] %q is invalid", i, j, eff)
			}
			supportedSet[eff] = struct{}{}
		}
		if len(r.ReasoningEffortMap) > gatewayPolicyMaxRelayEfforts {
			return fmt.Errorf("relay_routes[%d].reasoning_effort_map exceeds %d entries", i, gatewayPolicyMaxRelayEfforts)
		}
		for k, v := range r.ReasoningEffortMap {
			if k != strings.ToLower(strings.TrimSpace(k)) || !config.ValidReasoningEffortValue(k) {
				return fmt.Errorf("relay_routes[%d].reasoning_effort_map key %q is invalid", i, k)
			}
			if v != strings.ToLower(strings.TrimSpace(v)) || !config.ValidReasoningEffortValue(v) {
				return fmt.Errorf("relay_routes[%d].reasoning_effort_map target %q is invalid", i, v)
			}
			if len(supportedSet) > 0 {
				if _, ok := supportedSet[v]; !ok {
					return fmt.Errorf("relay_routes[%d].reasoning_effort_map target %q not in supported_reasoning_efforts", i, v)
				}
			}
		}
		if r.InlineRemoteImageURLs != nil && *r.InlineRemoteImageURLs && !r.Vision {
			return fmt.Errorf("relay_routes[%d].inline_remote_image_urls requires vision: true", i)
		}
		if len(r.Aliases) > gatewayPolicyMaxRelayAliases {
			return fmt.Errorf("relay_routes[%d].aliases exceeds %d entries", i, gatewayPolicyMaxRelayAliases)
		}
	}
	for i, r := range routes {
		owner := r.ID
		ownAliases := make(map[string]struct{}, len(r.Aliases))
		for j, rawAlias := range r.Aliases {
			if rawAlias == "" || strings.TrimSpace(rawAlias) != rawAlias || len(rawAlias) > gatewayPolicyMaxRelayStringLen || hasUnsafePolicyText(rawAlias, false) {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q is invalid", i, j, rawAlias)
			}
			lower := strings.ToLower(rawAlias)
			if lower == strings.ToLower(owner) {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q duplicates primary id %q", i, j, rawAlias, owner)
			}
			if _, dup := ownAliases[lower]; dup {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q is duplicated on route %q", i, j, rawAlias, owner)
			}
			ownAliases[lower] = struct{}{}
			if lower == "default" || strings.HasPrefix(lower, "malibu/") || config.IsPoolModelID(lower) {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q is reserved", i, j, rawAlias)
			}
			if mappedCanon, inPub := pubIDs[strings.TrimPrefix(lower, "malibu/")]; inPub && mappedCanon != owner {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q collides with public_model_ids entry for %q", i, j, rawAlias, mappedCanon)
			}
			aliasNorm := config.NormalizeModelKeyWithOverlay(rawAlias, pubIDs)
			if aliasNorm == "" || aliasNorm == "default" || config.IsPoolModelID(aliasNorm) {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q normalizes to reserved key", i, j, rawAlias)
			}
			if prev, exists := seenExact[lower]; exists && prev != owner {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q collides with %q", i, j, rawAlias, prev)
			}
			if prev, exists := seenNorm[aliasNorm]; exists && prev != owner {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q collides with %q under normalization", i, j, rawAlias, prev)
			}
			seenExact[lower] = owner
			seenNorm[aliasNorm] = owner
		}
	}
	return nil
}

func cloneGatewayPolicyRelayRoutes(in []GatewayPolicyRelayRoute) []GatewayPolicyRelayRoute {
	out := make([]GatewayPolicyRelayRoute, len(in))
	for i, r := range in {
		cp := r
		if r.Aliases != nil {
			cp.Aliases = append([]string(nil), r.Aliases...)
		}
		if r.SupportedReasoningEfforts != nil {
			cp.SupportedReasoningEfforts = append([]string(nil), r.SupportedReasoningEfforts...)
		}
		if r.ReasoningEffortMap != nil {
			cp.ReasoningEffortMap = make(map[string]string, len(r.ReasoningEffortMap))
			for k, v := range r.ReasoningEffortMap {
				cp.ReasoningEffortMap[k] = v
			}
		}
		if r.CustomTools != nil {
			v := *r.CustomTools
			cp.CustomTools = &v
		}
		if r.InlineRemoteImageURLs != nil {
			v := *r.InlineRemoteImageURLs
			cp.InlineRemoteImageURLs = &v
		}
		out[i] = cp
	}
	return out
}

func isPoolScopedVideoPolicyKey(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return config.IsPoolModelID(lower) || lower == "pool" || strings.HasPrefix(lower, "pool:") || strings.Contains(lower, "/pool/") || strings.HasSuffix(lower, "/pool")
}

func validateGatewayPolicyVideoRelayRoutes(routes []GatewayPolicyVideoRelayRoute, textRoutes []GatewayPolicyRelayRoute, pubIDs map[string]string) error {
	if len(routes) == 0 {
		return nil
	}
	if len(routes) > maxGatewayPolicyMapEntries {
		return fmt.Errorf("video_relay_routes exceeds %d entries", maxGatewayPolicyMapEntries)
	}
	seenExact := make(map[string]string, (len(routes)+len(textRoutes))*2)
	seenNorm := make(map[string]string, (len(routes)+len(textRoutes))*2)
	for _, tr := range textRoutes {
		owner := "relay_routes:" + tr.ID
		for _, tok := range append([]string{tr.ID}, tr.Aliases...) {
			low := strings.ToLower(strings.TrimSpace(tok))
			if low == "" {
				continue
			}
			seenExact[low] = owner
			if norm := config.NormalizeModelKeyWithOverlay(tok, pubIDs); norm != "" {
				seenNorm[norm] = owner
			}
		}
	}
	for i, r := range routes {
		if !gatewayPolicyRoutedKeyPattern.MatchString(r.ID) || r.ID == "default" || strings.HasPrefix(r.ID, "malibu/") || isPoolScopedVideoPolicyKey(r.ID) || hasUnsafePolicyText(r.ID, false) {
			return fmt.Errorf("video_relay_routes[%d].id %q is invalid", i, r.ID)
		}
		norm := config.NormalizeModelKeyWithOverlay(r.ID, pubIDs)
		if norm == "" || norm != r.ID || norm == "default" || isPoolScopedVideoPolicyKey(norm) {
			return fmt.Errorf("video_relay_routes[%d].id %q must be canonical (normalizes to %q)", i, r.ID, norm)
		}
		if mappedCanon, inPub := pubIDs[r.ID]; inPub && mappedCanon != r.ID {
			return fmt.Errorf("video_relay_routes[%d].id %q collides with public_model_ids entry for %q", i, r.ID, mappedCanon)
		}
		for pub, canon := range pubIDs {
			if canon == r.ID {
				return fmt.Errorf("video_relay_routes[%d].id %q cannot be targeted by public_model_ids[%q] (use aliases on video_relay_routes)", i, r.ID, pub)
			}
		}
		if prev, dup := seenExact[strings.ToLower(r.ID)]; dup {
			return fmt.Errorf("video_relay_routes[%d].id %q collides with %q", i, r.ID, prev)
		}
		if prev, dup := seenNorm[norm]; dup {
			return fmt.Errorf("video_relay_routes[%d].id %q collides with %q under normalization", i, r.ID, prev)
		}
		seenExact[strings.ToLower(r.ID)] = r.ID
		seenNorm[norm] = r.ID
		upID := strings.TrimSpace(r.UpstreamID)
		if upID == "" || upID != r.UpstreamID || len(upID) > gatewayPolicyMaxRelayStringLen || hasUnsafePolicyText(upID, false) {
			return fmt.Errorf("video_relay_routes[%d].upstream_id %q is invalid", i, r.UpstreamID)
		}
		if _, ok := allowedGatewayPolicyVideoRelayPaths[r.RelayPath]; !ok {
			return fmt.Errorf("video_relay_routes[%d].relay_path %q is not in allowlist", i, r.RelayPath)
		}
		if len(r.OwnedBy) > gatewayPolicyMaxOwnedByLen || strings.TrimSpace(r.OwnedBy) != r.OwnedBy || hasUnsafePolicyText(r.OwnedBy, true) {
			return fmt.Errorf("video_relay_routes[%d].owned_by %q is invalid", i, r.OwnedBy)
		}
		if len(r.Sizes) == 0 || len(r.Sizes) > gatewayPolicyMaxVideoSizes {
			return fmt.Errorf("video_relay_routes[%d].sizes must list 1..%d tokens", i, gatewayPolicyMaxVideoSizes)
		}
		seenSizes := make(map[string]struct{}, len(r.Sizes))
		for j, sz := range r.Sizes {
			if !gatewayPolicyVideoTokenPattern.MatchString(sz) {
				return fmt.Errorf("video_relay_routes[%d].sizes[%d] %q must be a lowercase token", i, j, sz)
			}
			if _, dup := seenSizes[sz]; dup {
				return fmt.Errorf("video_relay_routes[%d].sizes[%d] %q is listed twice", i, j, sz)
			}
			seenSizes[sz] = struct{}{}
		}
		if len(r.Seconds) == 0 || len(r.Seconds) > gatewayPolicyMaxVideoSecondsEntries {
			return fmt.Errorf("video_relay_routes[%d].seconds must list 1..%d durations", i, gatewayPolicyMaxVideoSecondsEntries)
		}
		seenSeconds := make(map[int]struct{}, len(r.Seconds))
		for j, sec := range r.Seconds {
			if sec < 1 || sec > config.MaxVideoModelSeconds {
				return fmt.Errorf("video_relay_routes[%d].seconds[%d] %d must be in 1..%d", i, j, sec, config.MaxVideoModelSeconds)
			}
			if _, dup := seenSeconds[sec]; dup {
				return fmt.Errorf("video_relay_routes[%d].seconds[%d] %d is listed twice", i, j, sec)
			}
			seenSeconds[sec] = struct{}{}
		}
		if r.TimeoutSeconds < 0 || r.TimeoutSeconds > config.MaxVideoModelTimeoutSeconds {
			return fmt.Errorf("video_relay_routes[%d].timeout_s must be in 0..%d", i, config.MaxVideoModelTimeoutSeconds)
		}
		if r.ContentTTLSeconds != 0 && (r.ContentTTLSeconds < config.MinVideoContentTTLSeconds || r.ContentTTLSeconds > config.MaxVideoContentTTLSeconds) {
			return fmt.Errorf("video_relay_routes[%d].content_ttl_s must be 0 or in %d..%d", i, config.MinVideoContentTTLSeconds, config.MaxVideoContentTTLSeconds)
		}
		if _, ok := allowedGatewayPolicyInputRefModes[r.InputReferenceMode]; !ok {
			return fmt.Errorf("video_relay_routes[%d].input_reference_mode %q is invalid", i, r.InputReferenceMode)
		}
		if r.InputReferenceMode != "" && !r.InputReference {
			return fmt.Errorf("video_relay_routes[%d].input_reference_mode requires input_reference: true", i)
		}
		if r.EndReference && !r.InputReference {
			return fmt.Errorf("video_relay_routes[%d].end_reference requires input_reference: true", i)
		}
		if r.VideoInput && (r.InputReference || r.EndReference) {
			return fmt.Errorf("video_relay_routes[%d].video_input cannot be combined with input_reference or end_reference", i)
		}
		if r.VideoInput && len(r.Seconds) > 0 {
			// The gateway bills a clip's measured length, so every whole
			// second between the shortest and longest must be sold.
			lo, hi := r.Seconds[0], r.Seconds[0]
			for _, sec := range r.Seconds {
				lo, hi = min(lo, sec), max(hi, sec)
			}
			if hi-lo+1 != len(r.Seconds) {
				return fmt.Errorf("video_relay_routes[%d].video_input needs seconds to list every whole second from %d to %d", i, lo, hi)
			}
		}
		if len(r.Aliases) > gatewayPolicyMaxRelayAliases {
			return fmt.Errorf("video_relay_routes[%d].aliases exceeds %d entries", i, gatewayPolicyMaxRelayAliases)
		}
	}
	for i, r := range routes {
		owner := r.ID
		ownAliases := make(map[string]struct{}, len(r.Aliases))
		for j, rawAlias := range r.Aliases {
			if rawAlias == "" || strings.TrimSpace(rawAlias) != rawAlias || !gatewayPolicyRelayAliasPattern.MatchString(rawAlias) || hasUnsafePolicyText(rawAlias, false) {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q is invalid", i, j, rawAlias)
			}
			lower := strings.ToLower(rawAlias)
			if lower == strings.ToLower(owner) {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q duplicates primary id %q", i, j, rawAlias, owner)
			}
			if _, dup := ownAliases[lower]; dup {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q is duplicated on route %q", i, j, rawAlias, owner)
			}
			ownAliases[lower] = struct{}{}
			if lower == "default" || strings.HasPrefix(lower, "malibu/") || isPoolScopedVideoPolicyKey(lower) {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q is reserved", i, j, rawAlias)
			}
			if mappedCanon, inPub := pubIDs[strings.TrimPrefix(lower, "malibu/")]; inPub && mappedCanon != owner {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q collides with public_model_ids entry for %q", i, j, rawAlias, mappedCanon)
			}
			for pub, canon := range pubIDs {
				if strings.EqualFold(canon, rawAlias) {
					return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q cannot be targeted by public_model_ids[%q] (use aliases on video_relay_routes)", i, j, rawAlias, pub)
				}
			}
			aliasNorm := config.NormalizeModelKeyWithOverlay(rawAlias, pubIDs)
			if aliasNorm == "" || aliasNorm == "default" || isPoolScopedVideoPolicyKey(aliasNorm) {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q normalizes to reserved key", i, j, rawAlias)
			}
			if prev, exists := seenExact[lower]; exists && prev != owner {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q collides with %q", i, j, rawAlias, prev)
			}
			if prev, exists := seenNorm[aliasNorm]; exists && prev != owner {
				return fmt.Errorf("video_relay_routes[%d].aliases[%d] %q collides with %q under normalization", i, j, rawAlias, prev)
			}
			seenExact[lower] = owner
			seenNorm[aliasNorm] = owner
		}
	}
	return nil
}

func cloneGatewayPolicyVideoRelayRoutes(in []GatewayPolicyVideoRelayRoute) []GatewayPolicyVideoRelayRoute {
	out := make([]GatewayPolicyVideoRelayRoute, len(in))
	for i, r := range in {
		cp := r
		if r.Aliases != nil {
			cp.Aliases = append([]string(nil), r.Aliases...)
		}
		if r.Sizes != nil {
			cp.Sizes = append([]string(nil), r.Sizes...)
		}
		if r.Seconds != nil {
			cp.Seconds = append([]int(nil), r.Seconds...)
		}
		out[i] = cp
	}
	return out
}

func validateResolvedRuntimePolicy(p, base *RuntimePolicy) error {
	if p.Routing.StickyEnabled && !p.hasKeyHashSecret {
		return errors.New("routing.sticky_enabled requires auth.key_hash_secret")
	}
	// CoordinatorHeaderTimeoutSeconds and CoordinatorConnectSeconds configure
	// boot-time http.Transport bounds and stay anchored to base.
	p.Timeouts.CoordinatorHeaderTimeoutSeconds = base.Timeouts.CoordinatorHeaderTimeoutSeconds
	p.Timeouts.CoordinatorConnectSeconds = base.Timeouts.CoordinatorConnectSeconds

	if p.Timeouts.CoordinatorAdmissionSeconds < base.Timeouts.CoordinatorConnectSeconds {
		return fmt.Errorf("timeouts.coordinator_admission_seconds (%d) must be >= boot timeouts.coordinator_connect_seconds (%d)",
			p.Timeouts.CoordinatorAdmissionSeconds, base.Timeouts.CoordinatorConnectSeconds)
	}
	effectiveNonStreamSeconds := p.Timeouts.CoordinatorRequestSeconds
	if p.Timeouts.NonStreamRequestSeconds > 0 {
		effectiveNonStreamSeconds = p.Timeouts.NonStreamRequestSeconds
	}
	requiredHeaderSeconds := p.Timeouts.CoordinatorAdmissionSeconds
	if effectiveNonStreamSeconds > requiredHeaderSeconds {
		requiredHeaderSeconds = effectiveNonStreamSeconds
	}
	if base.Timeouts.CoordinatorHeaderTimeoutSeconds < requiredHeaderSeconds {
		return fmt.Errorf("boot timeouts.coordinator_header_timeout_seconds (%d) must be >= max(coordinator_admission_seconds (%d), effective non_stream_request_seconds (%d))",
			base.Timeouts.CoordinatorHeaderTimeoutSeconds, p.Timeouts.CoordinatorAdmissionSeconds, effectiveNonStreamSeconds)
	}
	if p.Timeouts.FirstTokenSeconds > 0 && base.Timeouts.CoordinatorHeaderTimeoutSeconds < p.Timeouts.FirstTokenSeconds {
		return fmt.Errorf("boot timeouts.coordinator_header_timeout_seconds (%d) must be >= timeouts.first_token_seconds (%d)",
			base.Timeouts.CoordinatorHeaderTimeoutSeconds, p.Timeouts.FirstTokenSeconds)
	}
	if p.Timeouts.StreamCeilingMaxSeconds < p.Timeouts.StreamCeilingFloorSeconds {
		return fmt.Errorf("timeouts.stream_ceiling_max_seconds (%d) must be >= timeouts.stream_ceiling_floor_seconds (%d)",
			p.Timeouts.StreamCeilingMaxSeconds, p.Timeouts.StreamCeilingFloorSeconds)
	}
	if p.Timeouts.StreamCeilingMaxSeconds < p.Timeouts.CoordinatorRequestSeconds {
		return fmt.Errorf("timeouts.stream_ceiling_max_seconds (%d) must be >= timeouts.coordinator_request_seconds (%d)",
			p.Timeouts.StreamCeilingMaxSeconds, p.Timeouts.CoordinatorRequestSeconds)
	}
	longestRequestSeconds := p.Timeouts.StreamCeilingMaxSeconds
	if effectiveNonStreamSeconds > longestRequestSeconds {
		longestRequestSeconds = effectiveNonStreamSeconds
	}
	if int64(p.Quotas.ReservationMaxAgeHours)*3600 < int64(longestRequestSeconds)+60 {
		return fmt.Errorf("quotas.reservation_max_age_hours (%d) must exceed longest request bound (%ds) + 60s",
			p.Quotas.ReservationMaxAgeHours, longestRequestSeconds)
	}
	if p.requireRouterUpperBound {
		const routedHoldReaperSeconds = 3 * 3600
		longestRoutedSeconds := longestRequestSeconds
		if p.routerBackendTimeoutSec > longestRoutedSeconds {
			longestRoutedSeconds = p.routerBackendTimeoutSec
		}
		if int64(longestRoutedSeconds)+60 > routedHoldReaperSeconds {
			return fmt.Errorf("router_backend longest request bound (%ds) + 60s must not exceed coordinator routed hold reaper age (%ds)",
				longestRoutedSeconds, routedHoldReaperSeconds)
		}
	}
	if p.Timeouts.NonStreamRequestSeconds > 0 && p.Timeouts.NonStreamRequestSeconds < base.Timeouts.CoordinatorConnectSeconds {
		return fmt.Errorf("timeouts.non_stream_request_seconds (%d) must be >= boot timeouts.coordinator_connect_seconds (%d)",
			p.Timeouts.NonStreamRequestSeconds, base.Timeouts.CoordinatorConnectSeconds)
	}
	return nil
}

var errPolicyFetch = errors.New("gateway policy fetch failed")

func (s *Server) fetchCoordinatorGatewayPolicy(ctx context.Context) (GatewayPolicyEnvelope, int, error) {
	var env GatewayPolicyEnvelope
	baseURL := strings.TrimRight(s.coordinatorOperatorURL(), "/")
	if baseURL == "" {
		return env, 0, fmt.Errorf("%w: coordinator operator_url is empty", errPolicyFetch)
	}
	// Intentionally uses boot-measured s.cfg.CoordinatorTimeout() rather than
	// dynamic policy timeouts so a misconfigured runtime timeout cannot strand
	// policy polling or block recovery updates.
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.CoordinatorTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/internal/gateway-policy", nil)
	if err != nil {
		return env, 0, fmt.Errorf("%w: %w", errPolicyFetch, err)
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	resp, err := s.client.Do(req)
	if err != nil {
		return env, 0, fmt.Errorf("%w: %w", errPolicyFetch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return env, resp.StatusCode, fmt.Errorf("%w: coordinator /internal/gateway-policy returned HTTP %d", errPolicyFetch, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGatewayPolicyEnvelopeBytes+1))
	if err != nil {
		return env, resp.StatusCode, fmt.Errorf("%w: read /internal/gateway-policy response: %w", errPolicyFetch, err)
	}
	if int64(len(raw)) > maxGatewayPolicyEnvelopeBytes {
		return env, resp.StatusCode, fmt.Errorf("%w: /internal/gateway-policy response exceeds %d bytes", errPolicyFetch, maxGatewayPolicyEnvelopeBytes)
	}
	if err := decodeStrictPolicyJSON(raw, &env); err != nil {
		return env, resp.StatusCode, fmt.Errorf("%w: decode /internal/gateway-policy envelope: %w", errPolicyFetch, err)
	}
	return env, resp.StatusCode, nil
}

// PollRuntimePolicyOnce fetches /internal/gateway-policy once, verifies its
// Ed25519 signature against the measured keyring, enforces monotonic versioning
// and safety clamps, and atomically swaps the live RAM policy when updated.
func (s *Server) PollRuntimePolicyOnce(ctx context.Context) (RuntimePolicyStatus, error) {
	if s == nil {
		return RuntimePolicyStatus{}, errors.New("server is nil")
	}
	if !s.cfg.RuntimePolicy.Enabled {
		return s.RuntimePolicyStatus(), errors.New("runtime_policy is disabled")
	}
	keyring, keyErr := s.cfg.RuntimePolicy.Keyring()
	if keyErr != nil {
		return s.RuntimePolicyStatus(), keyErr
	}

	s.policyPollMu.Lock()
	defer s.policyPollMu.Unlock()

	now := s.now().UTC()
	env, statusCode, fetchErr := s.fetchCoordinatorGatewayPolicy(ctx)
	if fetchErr != nil {
		s.policyStateMu.Lock()
		s.policyState.lastCheckedAt = now
		// 404 means the coordinator has not loaded a signed policy yet; stay cleanly
		// on measured compose defaults (or keep any prior verified RAM snapshot).
		if statusCode == http.StatusNotFound && s.policy().Version == 0 {
			s.policyState.lastError = "coordinator policy not configured (using compose defaults)"
			out := s.runtimePolicyStatusLocked()
			s.policyStateMu.Unlock()
			return out, nil
		}
		s.policyState.fetchErrors++
		s.policyState.lastError = fetchErr.Error()
		out := s.runtimePolicyStatusLocked()
		s.policyStateMu.Unlock()
		slog.Warn("gateway runtime policy fetch failed", "error", fetchErr.Error(), "status", statusCode)
		return out, fetchErr
	}

	active := s.policy()
	base := s.runtimePolicyBase
	if base == nil {
		base = runtimePolicyFromConfig(s.cfg)
	}
	resolved, verifyErr := VerifyAndResolveRuntimePolicy(env, keyring, base, active, now)
	if verifyErr != nil {
		s.policyStateMu.Lock()
		s.policyState.lastCheckedAt = now
		s.policyState.verifyErrors++
		s.policyState.lastError = verifyErr.Error()
		out := s.runtimePolicyStatusLocked()
		s.policyStateMu.Unlock()
		slog.Warn("gateway runtime policy verify failed", "error", verifyErr.Error(), "key_id", env.KeyID)
		return out, verifyErr
	}

	unchanged := active != nil &&
		active.Version == resolved.Version &&
		active.SHA256 == resolved.SHA256 &&
		active.KeyID == resolved.KeyID
	if !unchanged {
		if s.routerBackend != nil {
			if relayErr := s.routerBackend.applyDynamicRoutesWithCommit(
				resolved.RelayRoutes,
				resolved.VideoRelayRoutes,
				resolved,
				now,
				func() { s.runtimePolicy.Store(resolved) },
			); relayErr != nil {
				s.policyStateMu.Lock()
				s.policyState.lastCheckedAt = now
				s.policyState.verifyErrors++
				s.policyState.lastError = relayErr.Error()
				out := s.runtimePolicyStatusLocked()
				s.policyStateMu.Unlock()
				slog.Warn("gateway runtime policy relay routes rejected", "error", relayErr.Error(), "version", resolved.Version)
				return out, relayErr
			}
		} else {
			s.runtimePolicy.Store(resolved)
		}
		s.invalidateDerivedRateCardCache()
		s.policyStateMu.Lock()
		s.policyState.lastCheckedAt = now
		s.policyState.reloadsOK++
		if len(resolved.ClampedFields) > 0 {
			s.policyState.clampsTotal += uint64(len(resolved.ClampedFields))
		}
		s.policyState.lastError = ""
		out := s.runtimePolicyStatusLocked()
		s.policyStateMu.Unlock()
		if len(resolved.ClampedFields) > 0 {
			slog.Warn("gateway runtime policy applied with clamped fields",
				"version", resolved.Version,
				"key_id", resolved.KeyID,
				"clamped", strings.Join(resolved.ClampedFields, ","))
		} else {
			slog.Info("gateway runtime policy applied",
				"version", resolved.Version,
				"key_id", resolved.KeyID,
				"sha256", resolved.SHA256[:12])
		}
		s.wakeModelSlots()
		return out, nil
	}
	s.policyStateMu.Lock()
	s.policyState.lastCheckedAt = now
	s.policyState.lastError = ""
	out := s.runtimePolicyStatusLocked()
	s.policyStateMu.Unlock()
	return out, nil
}

// RunRuntimePolicyPoller runs an initial policy poll at startup and refreshes
// periodically until ctx is cancelled.
func (s *Server) RunRuntimePolicyPoller(ctx context.Context) {
	if s == nil || !s.cfg.RuntimePolicy.Enabled {
		return
	}
	_, _ = s.PollRuntimePolicyOnce(ctx)
	interval := time.Duration(s.cfg.RuntimePolicy.PollIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = time.Duration(config.DefaultRuntimePolicyPollSeconds) * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = s.PollRuntimePolicyOnce(ctx)
		}
	}
}

// RuntimePolicyStatus returns the current live runtime policy metadata and
// poller diagnostics.
func (s *Server) RuntimePolicyStatus() RuntimePolicyStatus {
	if s == nil {
		return RuntimePolicyStatus{}
	}
	s.policyStateMu.Lock()
	defer s.policyStateMu.Unlock()
	return s.runtimePolicyStatusLocked()
}

func (s *Server) runtimePolicyStatusLocked() RuntimePolicyStatus {
	active := s.policy()
	keyIDs := make([]string, 0, len(s.cfg.RuntimePolicy.SigningPublicKeys))
	for k := range s.cfg.RuntimePolicy.SigningPublicKeys {
		keyIDs = append(keyIDs, k)
	}
	sort.Strings(keyIDs)
	out := RuntimePolicyStatus{
		Enabled:               s.cfg.RuntimePolicy.Enabled,
		Source:                active.Source,
		Version:               active.Version,
		SHA256:                active.SHA256,
		KeyID:                 active.KeyID,
		LastError:             s.policyState.lastError,
		ClampedFields:         append([]string(nil), active.ClampedFields...),
		ConfiguredKeys:        keyIDs,
		PollIntervalSec:       s.cfg.RuntimePolicy.PollIntervalSeconds,
		RelayRoutesCount:      len(active.RelayRoutes),
		VideoRelayRoutesCount: len(active.VideoRelayRoutes),
	}
	if !active.GeneratedAt.IsZero() {
		out.GeneratedAt = active.GeneratedAt.UTC().Format(time.RFC3339)
	}
	if !active.ExpiresAt.IsZero() {
		out.ExpiresAt = active.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if !active.AppliedAt.IsZero() {
		out.AppliedAt = active.AppliedAt.UTC().Format(time.RFC3339)
	}
	if !s.policyState.lastCheckedAt.IsZero() {
		out.LastCheckedAt = s.policyState.lastCheckedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (s *Server) handleAdminPolicyStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.RuntimePolicyStatus())
}

func (s *Server) handleAdminPolicyReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	status, err := s.PollRuntimePolicyOnce(r.Context())
	if err != nil {
		code := "invalid_request"
		httpStatus := http.StatusUnprocessableEntity
		if !status.Enabled {
			httpStatus = http.StatusBadRequest
		} else if errors.Is(err, errPolicyFetch) {
			code = "coordinator_unavailable"
			httpStatus = http.StatusBadGateway
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(httpStatus)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"type":    "invalid_request_error",
				"code":    code,
				"message": err.Error(),
			},
			"status": status,
		})
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) runtimePolicyPrometheus() string {
	s.policyStateMu.Lock()
	active := s.policy()
	appliedUnix := int64(0)
	if !active.AppliedAt.IsZero() {
		appliedUnix = active.AppliedAt.Unix()
	}
	fetchErrs := s.policyState.fetchErrors
	verifyErrs := s.policyState.verifyErrors
	reloadsOK := s.policyState.reloadsOK
	clampsTotal := s.policyState.clampsTotal
	s.policyStateMu.Unlock()

	var b strings.Builder
	b.WriteString("# HELP macprovider_gateway_policy_version Active signed gateway runtime policy version (0 when on compose defaults).\n")
	b.WriteString("# TYPE macprovider_gateway_policy_version gauge\n")
	b.WriteString("macprovider_gateway_policy_version ")
	b.WriteString(strconv.FormatInt(active.Version, 10))
	b.WriteString("\n# HELP macprovider_gateway_policy_applied_timestamp_seconds Unix timestamp when the active runtime policy was applied.\n")
	b.WriteString("# TYPE macprovider_gateway_policy_applied_timestamp_seconds gauge\n")
	b.WriteString("macprovider_gateway_policy_applied_timestamp_seconds ")
	b.WriteString(strconv.FormatInt(appliedUnix, 10))
	b.WriteString("\n# HELP macprovider_gateway_policy_reloads_total Total successful runtime policy reloads.\n")
	b.WriteString("# TYPE macprovider_gateway_policy_reloads_total counter\n")
	b.WriteString("macprovider_gateway_policy_reloads_total ")
	b.WriteString(strconv.FormatUint(reloadsOK, 10))
	b.WriteString("\n# HELP macprovider_gateway_policy_fetch_errors_total Total runtime policy coordinator fetch failures.\n")
	b.WriteString("# TYPE macprovider_gateway_policy_fetch_errors_total counter\n")
	b.WriteString("macprovider_gateway_policy_fetch_errors_total ")
	b.WriteString(strconv.FormatUint(fetchErrs, 10))
	b.WriteString("\n# HELP macprovider_gateway_policy_verify_errors_total Total runtime policy signature/schema/rollback failures.\n")
	b.WriteString("# TYPE macprovider_gateway_policy_verify_errors_total counter\n")
	b.WriteString("macprovider_gateway_policy_verify_errors_total ")
	b.WriteString(strconv.FormatUint(verifyErrs, 10))
	b.WriteString("\n# HELP macprovider_gateway_policy_clamped_fields_total Total policy fields clamped to enclave safety bounds.\n")
	b.WriteString("# TYPE macprovider_gateway_policy_clamped_fields_total counter\n")
	b.WriteString("macprovider_gateway_policy_clamped_fields_total ")
	b.WriteString(strconv.FormatUint(clampsTotal, 10))
	b.WriteByte('\n')
	return b.String()
}
