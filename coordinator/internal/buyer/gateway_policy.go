package buyer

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
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/poolmanifest"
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

	maxGatewayPolicyBytes               = 256 << 10
	maxGatewayPolicySigBytes            = 16 << 10
	gatewayPolicyMaxFutureSkew          = 5 * time.Minute
	maxGatewayPolicyMapEntries          = 256
	gatewayPolicyMaxOutputCeiling       = int64(262144)
	gatewayPolicyMaxContextWindow       = 4_000_000
	gatewayPolicyMaxHeaderTimeoutSec    = 600
	gatewayPolicyMaxRelayAliases        = 16
	gatewayPolicyMaxRelayEfforts        = 16
	gatewayPolicyMaxOwnedByLen          = 128
	gatewayPolicyMaxRelayStringLen      = 256
	gatewayPolicyMaxVideoSizes          = 32
	gatewayPolicyMaxVideoSecondsEntries = 32
	gatewayPolicyMaxVideoSeconds        = 3600
	gatewayPolicyMaxVideoTimeoutSec     = 4 * 3600
	gatewayPolicyMinVideoContentTTLSec  = 8 * 3600
	gatewayPolicyMaxVideoContentTTLSec  = 30 * 24 * 3600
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
	"":                 {},
	"form_url":         {},
	"metadata_content": {},
}

var allowedGatewayPolicyReasoningEfforts = map[string]struct{}{
	"none":    {},
	"minimal": {},
	"low":     {},
	"medium":  {},
	"high":    {},
	"xhigh":   {},
	"max":     {},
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
	// EndReference needs InputReference. A gateway older than this field
	// refuses the whole policy (unknown field), so roll gateways first.
	EndReference bool `json:"end_reference,omitempty"`
	// VideoInput lets the route take an input video clip. A gateway older
	// than this field refuses the whole policy (unknown field), so roll
	// gateways first.
	VideoInput bool `json:"video_input,omitempty"`
	BuyerRef   bool `json:"buyer_ref,omitempty"`
}

// GatewayPolicyEnvelope is returned by GET /internal/gateway-policy over mTLS
// + service bearer auth. Transport never confers policy trust; the gateway
// verifies key_id and signature_base64 against its measured compose keyring.
type GatewayPolicyEnvelope struct {
	PolicyBase64    string `json:"policy_base64"`
	KeyID           string `json:"key_id"`
	SignatureBase64 string `json:"signature_base64"`
}

// GatewayPolicySnapshot holds the verified, signed gateway policy envelope in RAM.
type GatewayPolicySnapshot struct {
	PolicyBase64     string
	KeyID            string
	SignatureBase64  string
	Version          int64
	SHA256           string
	LoadedAt         time.Time
	PublicModelIDs   map[string]string
	PublicCanonToID  map[string]string
	RoutedRateCard   config.RoutedRateCard
	RelayRoutes      []GatewayPolicyRelayRoute
	VideoRelayRoutes []GatewayPolicyVideoRelayRoute
}

type gatewayPolicySidecar struct {
	KeyID           string `json:"key_id"`
	SignatureBase64 string `json:"signature_base64"`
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

func readBoundedUTF8File(path string, maxBytes int64, label string) ([]byte, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, fmt.Errorf("%s path is empty", label)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", label, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", label, maxBytes)
	}
	if len(raw) == 0 || !utf8.Valid(raw) {
		return nil, fmt.Errorf("%s must be non-empty valid UTF-8", label)
	}
	return raw, nil
}

func validateNonNegativeInt64(name string, v *int64) error {
	if v != nil && *v < 0 {
		return fmt.Errorf("%s must be >= 0", name)
	}
	return nil
}

func validateNonNegativeInt(name string, v *int) error {
	if v != nil && *v < 0 {
		return fmt.Errorf("%s must be >= 0", name)
	}
	return nil
}

// LoadAndVerifyGatewayPolicy reads, signature-verifies, schema-checks, and
// monotonicity-checks a signed gateway policy file pair before returning a
// RAM-only snapshot ready for /internal/gateway-policy.
func LoadAndVerifyGatewayPolicy(
	path, sigPath string,
	keyring map[string]ed25519.PublicKey,
	prev *GatewayPolicySnapshot,
	now time.Time,
) (*GatewayPolicySnapshot, error) {
	if len(keyring) == 0 {
		return nil, errors.New("gateway_policy signing_public_keys is empty")
	}
	raw, err := readBoundedUTF8File(path, maxGatewayPolicyBytes, "gateway_policy.path")
	if err != nil {
		return nil, err
	}
	sigRaw, err := readBoundedUTF8File(sigPath, maxGatewayPolicySigBytes, "gateway_policy.signature_path")
	if err != nil {
		return nil, err
	}

	var sidecar gatewayPolicySidecar
	if err := decodeStrictPolicyJSON(sigRaw, &sidecar); err != nil {
		return nil, fmt.Errorf("gateway_policy signature decode: %w", err)
	}
	if sidecar.KeyID == "" || strings.TrimSpace(sidecar.KeyID) != sidecar.KeyID {
		return nil, errors.New("gateway_policy signature key_id must be trimmed non-empty")
	}
	pub, ok := keyring[sidecar.KeyID]
	if !ok {
		return nil, fmt.Errorf("gateway_policy uses unknown key_id %q", sidecar.KeyID)
	}
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("gateway_policy invalid public key size for key_id %q", sidecar.KeyID)
	}
	sigBytes, err := base64.StdEncoding.Strict().DecodeString(sidecar.SignatureBase64)
	if err != nil || len(sigBytes) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(sigBytes) != sidecar.SignatureBase64 {
		return nil, errors.New("gateway_policy signature_base64 must be canonical padded base64 Ed25519 signature")
	}
	signedPayload := make([]byte, 0, len(GatewayPolicySignatureDomain)+len(raw))
	signedPayload = append(signedPayload, GatewayPolicySignatureDomain...)
	signedPayload = append(signedPayload, raw...)
	if !ed25519.Verify(pub, signedPayload, sigBytes) {
		return nil, errors.New("gateway_policy signature verification failed")
	}

	var doc gatewayPolicyDocument
	if err := decodeStrictPolicyJSON(raw, &doc); err != nil {
		return nil, fmt.Errorf("gateway_policy document decode: %w", err)
	}
	if doc.SchemaVersion != GatewayPolicySchemaV1 {
		return nil, fmt.Errorf("gateway_policy schema_version %q != %q", doc.SchemaVersion, GatewayPolicySchemaV1)
	}
	if doc.Version <= 0 {
		return nil, errors.New("gateway_policy version must be > 0")
	}
	genAt, err := time.Parse(time.RFC3339, strings.TrimSpace(doc.GeneratedAt))
	if err != nil {
		return nil, fmt.Errorf("gateway_policy generated_at must be RFC3339: %w", err)
	}
	if genAt.UTC().After(now.UTC().Add(gatewayPolicyMaxFutureSkew)) {
		return nil, fmt.Errorf("gateway_policy generated_at %s exceeds future skew tolerance", genAt.UTC().Format(time.RFC3339))
	}
	if expRaw := strings.TrimSpace(doc.ExpiresAt); expRaw != "" {
		expAt, err := time.Parse(time.RFC3339, expRaw)
		if err != nil {
			return nil, fmt.Errorf("gateway_policy expires_at must be RFC3339: %w", err)
		}
		if !expAt.UTC().After(genAt.UTC()) {
			return nil, fmt.Errorf("gateway_policy expires_at must be after generated_at")
		}
		if now.UTC().After(expAt.UTC()) {
			return nil, fmt.Errorf("gateway_policy expired at %s", expAt.UTC().Format(time.RFC3339))
		}
	}
	if err := validateGatewayPolicyDocumentFields(&doc); err != nil {
		return nil, err
	}

	sum := sha256.Sum256(raw)
	sumHex := hex.EncodeToString(sum[:])
	if prev != nil {
		if doc.Version < prev.Version {
			return nil, fmt.Errorf("gateway_policy version rollback: got %d < active %d", doc.Version, prev.Version)
		}
		if doc.Version == prev.Version && sumHex != prev.SHA256 {
			return nil, fmt.Errorf("gateway_policy version conflict: version %d sha256 %s != active %s", doc.Version, sumHex, prev.SHA256)
		}
	}

	var pubIDs map[string]string
	var canonToPub map[string]string
	if len(doc.PublicModelIDs) > 0 {
		pubIDs = make(map[string]string, len(doc.PublicModelIDs))
		canonToPub = make(map[string]string, len(doc.PublicModelIDs))
		for k, v := range doc.PublicModelIDs {
			pubIDs[k] = v
			canonToPub[v] = k
		}
	}
	var routedCard config.RoutedRateCard
	if len(doc.RoutedRateCard) > 0 {
		routedCard = make(config.RoutedRateCard, len(doc.RoutedRateCard))
		for model, entry := range doc.RoutedRateCard {
			rcEntry := config.RateCardEntry{
				PromptCreditsPerMtok:     *entry.PromptCreditsPerMtok,
				CompletionCreditsPerMtok: *entry.CompletionCreditsPerMtok,
			}
			rcEntry.SetPromptCacheHitCreditsPerMtok(*entry.PromptCacheHitCreditsPerMtok)
			routedCard[model] = rcEntry
		}
	}
	var relayRoutes []GatewayPolicyRelayRoute
	if len(doc.RelayRoutes) > 0 {
		relayRoutes = cloneGatewayPolicyRelayRoutes(doc.RelayRoutes)
	}
	var videoRelayRoutes []GatewayPolicyVideoRelayRoute
	if len(doc.VideoRelayRoutes) > 0 {
		videoRelayRoutes = cloneGatewayPolicyVideoRelayRoutes(doc.VideoRelayRoutes)
	}
	return &GatewayPolicySnapshot{
		PolicyBase64:     base64.StdEncoding.EncodeToString(raw),
		KeyID:            sidecar.KeyID,
		SignatureBase64:  sidecar.SignatureBase64,
		Version:          doc.Version,
		SHA256:           sumHex,
		LoadedAt:         now.UTC(),
		PublicModelIDs:   pubIDs,
		PublicCanonToID:  canonToPub,
		RoutedRateCard:   routedCard,
		RelayRoutes:      relayRoutes,
		VideoRelayRoutes: videoRelayRoutes,
	}, nil
}

func validateGatewayPolicyDocumentFields(doc *gatewayPolicyDocument) error {
	if l := doc.Limits; l != nil {
		for _, pair := range []struct {
			name string
			val  *int64
		}{
			{"limits.max_tokens_per_request", l.MaxTokensPerRequest},
			{"limits.demo_max_tokens_per_request", l.DemoMaxTokensPerRequest},
			{"limits.max_feedback_body_bytes", l.MaxFeedbackBodyBytes},
			{"limits.request_body_bytes", l.RequestBodyBytes},
		} {
			if err := validateNonNegativeInt64(pair.name, pair.val); err != nil {
				return err
			}
		}
		for _, pair := range []struct {
			name string
			val  *int
		}{
			{"limits.max_feedback_comment_bytes", l.MaxFeedbackCommentBytes},
			{"limits.feedback_requests_per_ip_per_hour", l.FeedbackRequestsPerIPPerHour},
		} {
			if err := validateNonNegativeInt(pair.name, pair.val); err != nil {
				return err
			}
		}
		if len(l.ModelMaxOutputTokens) > maxGatewayPolicyMapEntries {
			return fmt.Errorf("limits.model_max_output_tokens exceeds %d entries", maxGatewayPolicyMapEntries)
		}
		seenOutputNorm := make(map[string]string, len(l.ModelMaxOutputTokens))
		for k, v := range l.ModelMaxOutputTokens {
			norm := billing.NormalizeModelKey(strings.TrimSpace(k))
			if norm == "" {
				return fmt.Errorf("limits.model_max_output_tokens contains empty model key %q", k)
			}
			if prevKey, dup := seenOutputNorm[norm]; dup {
				return fmt.Errorf("limits.model_max_output_tokens normalized collision between %q and %q", prevKey, k)
			}
			seenOutputNorm[norm] = k
			if v <= 0 {
				return fmt.Errorf("limits.model_max_output_tokens[%q] must be > 0", k)
			}
		}
		if len(l.ModelSharedConcurrency) > maxGatewayPolicyMapEntries {
			return fmt.Errorf("limits.model_shared_concurrency exceeds %d entries", maxGatewayPolicyMapEntries)
		}
		seenSlotNorm := make(map[string]string, len(l.ModelSharedConcurrency))
		for k, entry := range l.ModelSharedConcurrency {
			norm := billing.NormalizeModelKey(strings.TrimSpace(k))
			if norm == "" {
				return fmt.Errorf("limits.model_shared_concurrency contains empty model key %q", k)
			}
			if prevKey, dup := seenSlotNorm[norm]; dup {
				return fmt.Errorf("limits.model_shared_concurrency normalized collision between %q and %q", prevKey, k)
			}
			seenSlotNorm[norm] = k
			if entry.MaxInFlight <= 0 {
				return fmt.Errorf("limits.model_shared_concurrency[%q].max_in_flight must be > 0", k)
			}
			if (entry.LongPromptTokens != nil && *entry.LongPromptTokens < 0) || (entry.LongPromptMaxInFlight != nil && *entry.LongPromptMaxInFlight < 0) {
				return fmt.Errorf("limits.model_shared_concurrency[%q].long_prompt_tokens and long_prompt_max_in_flight must be >= 0", k)
			}
			if entry.LongPromptMaxInFlight != nil && *entry.LongPromptMaxInFlight > entry.MaxInFlight {
				return fmt.Errorf("limits.model_shared_concurrency[%q].long_prompt_max_in_flight must be <= max_in_flight", k)
			}
			if len(entry.ExemptAccountIDs) > maxGatewayPolicyMapEntries {
				return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids exceeds %d entries", k, maxGatewayPolicyMapEntries)
			}
			seenExempt := make(map[string]struct{}, len(entry.ExemptAccountIDs))
			for idx, id := range entry.ExemptAccountIDs {
				trimmed := strings.TrimSpace(id)
				if trimmed == "" || trimmed != id || strings.HasPrefix(trimmed, "demo:") {
					return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids[%d] invalid account ID", k, idx)
				}
				if _, dup := seenExempt[trimmed]; dup {
					return fmt.Errorf("limits.model_shared_concurrency[%q].exempt_account_ids duplicates %q", k, trimmed)
				}
				seenExempt[trimmed] = struct{}{}
			}
		}
	}
	if q := doc.Quotas; q != nil {
		if q.ReservationMaxAgeHours != nil && *q.ReservationMaxAgeHours < 2 {
			return errors.New("quotas.reservation_max_age_hours must be >= 2")
		}
		if q.IdlessDedupeWindowSeconds != nil && *q.IdlessDedupeWindowSeconds > 3600 {
			return errors.New("quotas.idless_dedupe_window_seconds must be <= 3600")
		}
		for _, pair := range []struct {
			name string
			val  *int64
		}{
			{"quotas.account_daily_tokens", q.AccountDailyTokens},
			{"quotas.demo_daily_tokens_per_ip", q.DemoDailyTokensPerIP},
		} {
			if err := validateNonNegativeInt64(pair.name, pair.val); err != nil {
				return err
			}
		}
		for _, pair := range []struct {
			name string
			val  *int
		}{
			{"quotas.demo_sessions_per_ip_per_hour", q.DemoSessionsPerIPPerHour},
			{"quotas.account_concurrency", q.AccountConcurrency},
			{"quotas.wholesale_account_concurrency", q.WholesaleAccountConcurrency},
			{"quotas.account_request_rate_per_second", q.AccountRequestRatePerSecond},
			{"quotas.demo_concurrency", q.DemoConcurrency},
			{"quotas.signup_accounts_per_ip_per_day", q.SignupAccountsPerIPPerDay},
			{"quotas.github_signup_accounts_per_ip_per_day", q.GitHubSignupAccountsPerIPPerDay},
			{"quotas.github_signup_accounts_per_subnet_per_day", q.GitHubSignupAccountsPerSubnetPerDay},
			{"quotas.github_signup_global_per_day", q.GitHubSignupGlobalPerDay},
			{"quotas.google_signup_accounts_per_ip_per_day", q.GoogleSignupAccountsPerIPPerDay},
			{"quotas.google_signup_accounts_per_subnet_per_day", q.GoogleSignupAccountsPerSubnetPerDay},
			{"quotas.google_signup_global_per_day", q.GoogleSignupGlobalPerDay},
			{"quotas.wallet_signup_accounts_per_ip_per_day", q.WalletSignupAccountsPerIPPerDay},
			{"quotas.wallet_signup_accounts_per_subnet_per_day", q.WalletSignupAccountsPerSubnetPerDay},
			{"quotas.wallet_signup_global_per_day", q.WalletSignupGlobalPerDay},
			{"quotas.instant_signup_per_subnet_per_day", q.InstantSignupPerSubnetPerDay},
			{"quotas.instant_signup_per_email_per_day", q.InstantSignupPerEmailPerDay},
			{"quotas.instant_signup_global_per_day", q.InstantSignupGlobalPerDay},
			{"quotas.instant_signup_concurrency", q.InstantSignupConcurrency},
			{"quotas.instant_signup_request_rate_per_second", q.InstantSignupRequestRatePerSecond},
			{"quotas.free_account_concurrency", q.FreeAccountConcurrency},
		} {
			if err := validateNonNegativeInt(pair.name, pair.val); err != nil {
				return err
			}
		}
	}
	if c := doc.Capacity; c != nil {
		if err := validateNonNegativeInt64("capacity.monthly_budget_usd", c.MonthlyBudgetUSD); err != nil {
			return err
		}
		for _, pair := range []struct {
			name string
			val  *int
		}{
			{"capacity.ready_provider_degraded_threshold", c.ReadyProviderDegradedThreshold},
			{"capacity.projected_cost_tier1_percent", c.ProjectedCostTier1Percent},
			{"capacity.tier_cooldown_seconds", c.TierCooldownSeconds},
		} {
			if err := validateNonNegativeInt(pair.name, pair.val); err != nil {
				return err
			}
		}
	}
	if r503 := doc.Retry503; r503 != nil {
		for _, pair := range []struct {
			name string
			val  *int
		}{
			{"retry_503.max_attempts", r503.MaxAttempts},
			{"retry_503.backoff_base_ms", r503.BackoffBaseMs},
			{"retry_503.backoff_max_ms", r503.BackoffMaxMs},
		} {
			if err := validateNonNegativeInt(pair.name, pair.val); err != nil {
				return err
			}
		}
	}
	if rt := doc.Routing; rt != nil {
		if err := validateNonNegativeInt("routing.sticky_ttl_s", rt.StickyTTLS); err != nil {
			return err
		}
	}
	if t := doc.Timeouts; t != nil {
		for _, pair := range []struct {
			name string
			val  *int
		}{
			{"timeouts.coordinator_request_seconds", t.CoordinatorRequestSeconds},
			{"timeouts.coordinator_admission_seconds", t.CoordinatorAdmissionSeconds},
			{"timeouts.first_token_seconds", t.FirstTokenSeconds},
			{"timeouts.first_token_prefill_tokens_per_second", t.FirstTokenPrefillTokensPerSecond},
			{"timeouts.stream_ceiling_floor_seconds", t.StreamCeilingFloorSeconds},
			{"timeouts.stream_ceiling_per_token_ms", t.StreamCeilingPerTokenMS},
			{"timeouts.stream_ceiling_max_seconds", t.StreamCeilingMaxSeconds},
			{"timeouts.free_stream_max_seconds", t.FreeStreamMaxSeconds},
			{"timeouts.non_stream_request_seconds", t.NonStreamRequestSeconds},
			{"timeouts.streaming_idle_ms", t.StreamingIdleMS},
			{"timeouts.decode_idle_shared_prefill_max_ms", t.DecodeIdleSharedPrefillMaxMS},
		} {
			if err := validateNonNegativeInt(pair.name, pair.val); err != nil {
				return err
			}
		}
		if t.StreamCeilingMaxSeconds != nil && t.StreamCeilingFloorSeconds != nil && *t.StreamCeilingMaxSeconds < *t.StreamCeilingFloorSeconds {
			return errors.New("timeouts.stream_ceiling_max_seconds must be >= timeouts.stream_ceiling_floor_seconds")
		}
		if t.StreamCeilingMaxSeconds != nil && t.CoordinatorRequestSeconds != nil && *t.StreamCeilingMaxSeconds < *t.CoordinatorRequestSeconds {
			return errors.New("timeouts.stream_ceiling_max_seconds must be >= timeouts.coordinator_request_seconds")
		}
	}
	if doc.Limits != nil && doc.Limits.MaxFeedbackCommentBytes != nil && doc.Limits.MaxFeedbackBodyBytes != nil &&
		int64(*doc.Limits.MaxFeedbackCommentBytes) > *doc.Limits.MaxFeedbackBodyBytes {
		return errors.New("limits.max_feedback_comment_bytes must be <= limits.max_feedback_body_bytes")
	}
	if doc.Retry503 != nil && doc.Retry503.BackoffMaxMs != nil && doc.Retry503.BackoffBaseMs != nil &&
		*doc.Retry503.BackoffMaxMs < *doc.Retry503.BackoffBaseMs {
		return errors.New("retry_503.backoff_max_ms must be >= retry_503.backoff_base_ms")
	}
	if doc.Quotas != nil && doc.Quotas.ReservationMaxAgeHours != nil && doc.Timeouts != nil {
		longest := 0
		if doc.Timeouts.StreamCeilingMaxSeconds != nil {
			longest = max(longest, min(*doc.Timeouts.StreamCeilingMaxSeconds, 10_740))
		}
		if doc.Timeouts.NonStreamRequestSeconds != nil && *doc.Timeouts.NonStreamRequestSeconds > 0 {
			longest = max(longest, min(*doc.Timeouts.NonStreamRequestSeconds, 7200))
		} else if doc.Timeouts.CoordinatorRequestSeconds != nil {
			longest = max(longest, min(*doc.Timeouts.CoordinatorRequestSeconds, 7200))
		}
		resHours := *doc.Quotas.ReservationMaxAgeHours
		if resHours > 168 {
			resHours = 168
		}
		if int64(resHours)*3600 < int64(longest)+60 {
			return fmt.Errorf("quotas.reservation_max_age_hours (%d) must exceed longest request bound (%ds) + 60s", *doc.Quotas.ReservationMaxAgeHours, longest)
		}
	}
	if a := doc.Auth; a != nil && a.WholesaleAccountIDs != nil {
		if len(*a.WholesaleAccountIDs) > maxGatewayPolicyMapEntries {
			return fmt.Errorf("auth.wholesale_account_ids exceeds %d entries", maxGatewayPolicyMapEntries)
		}
		seen := make(map[string]struct{}, len(*a.WholesaleAccountIDs))
		for idx, rawID := range *a.WholesaleAccountIDs {
			id := strings.TrimSpace(rawID)
			if id == "" || id != rawID || strings.HasPrefix(id, "demo:") {
				return fmt.Errorf("auth.wholesale_account_ids[%d] invalid account ID", idx)
			}
			if _, dup := seen[id]; dup {
				return fmt.Errorf("auth.wholesale_account_ids duplicates %q", id)
			}
			seen[id] = struct{}{}
		}
	}
	if len(doc.PublicModelIDs) > maxGatewayPolicyMapEntries {
		return fmt.Errorf("public_model_ids exceeds %d entries", maxGatewayPolicyMapEntries)
	}
	seenCanon := make(map[string]string, len(doc.PublicModelIDs))
	for pub, canon := range doc.PublicModelIDs {
		if !gatewayPolicyPublicIDPattern.MatchString(pub) || pub == "default" || isPoolScopedPolicyKey(pub) || strings.HasPrefix(pub, "malibu/") {
			return fmt.Errorf("public_model_ids: invalid public model id %q", pub)
		}
		if !gatewayPolicyCanonicalKeyPattern.MatchString(canon) || canon == "default" || isPoolScopedPolicyKey(canon) || strings.HasPrefix(canon, "malibu/") {
			return fmt.Errorf("public_model_ids[%q]: invalid canonical key %q", pub, canon)
		}
		if billing.HasCompiledPublicModelID(pub) || billing.NormalizeModelKey(pub) != pub || billing.PublicModelIDFor(canon) != "" {
			return fmt.Errorf("public_model_ids[%q]: cannot override existing compiled/signed native key", pub)
		}
		if prevPub, dup := seenCanon[canon]; dup {
			return fmt.Errorf("public_model_ids: canonical key %q mapped by both %q and %q", canon, prevPub, pub)
		}
		if _, isPub := doc.PublicModelIDs[canon]; isPub {
			return fmt.Errorf("public_model_ids[%q]: chaining canonical key %q to another public_model_id is forbidden", pub, canon)
		}
		seenCanon[canon] = pub
	}
	if len(doc.DemandModelIDs) > maxGatewayPolicyMapEntries {
		return fmt.Errorf("demand_model_ids exceeds %d entries", maxGatewayPolicyMapEntries)
	}
	seenDemand := make(map[string]struct{}, len(doc.DemandModelIDs))
	for idx, id := range doc.DemandModelIDs {
		if !gatewayPolicyCanonicalKeyPattern.MatchString(id) || id == "default" || isPoolScopedPolicyKey(id) {
			return fmt.Errorf("demand_model_ids[%d]: invalid model id %q", idx, id)
		}
		if _, dup := seenDemand[id]; dup {
			return fmt.Errorf("demand_model_ids duplicates %q", id)
		}
		seenDemand[id] = struct{}{}
	}
	if err := validateGatewayPolicyRoutedRateCard(doc.RoutedRateCard, doc.PublicModelIDs); err != nil {
		return err
	}
	if err := validateGatewayPolicyRelayRoutes(doc.RelayRoutes, doc.PublicModelIDs, doc.RoutedRateCard); err != nil {
		return err
	}
	if err := validateGatewayPolicyVideoRelayRoutes(doc.VideoRelayRoutes, doc.RelayRoutes, doc.PublicModelIDs); err != nil {
		return err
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
		if !gatewayPolicyRoutedKeyPattern.MatchString(model) || model == "default" || strings.HasPrefix(model, "malibu/") || isPoolScopedPolicyKey(model) {
			return fmt.Errorf("routed_rate_card: invalid model key %q", model)
		}
		norm := billing.NormalizeModelKeyWithOverlay(model, pubIDs)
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
		if !gatewayPolicyRoutedKeyPattern.MatchString(r.ID) || r.ID == "default" || strings.HasPrefix(r.ID, "malibu/") || isPoolScopedPolicyKey(r.ID) || hasUnsafePolicyText(r.ID, false) {
			return fmt.Errorf("relay_routes[%d].id %q is invalid", i, r.ID)
		}
		norm := billing.NormalizeModelKeyWithOverlay(r.ID, pubIDs)
		if norm == "" || norm != r.ID || norm == "default" || isPoolScopedPolicyKey(norm) {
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
		if r.MaxOutputTokens < 1 || r.MaxOutputTokens > gatewayPolicyMaxOutputCeiling {
			return fmt.Errorf("relay_routes[%d].max_output_tokens must be in 1..%d", i, gatewayPolicyMaxOutputCeiling)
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
			normEff := strings.ToLower(strings.TrimSpace(eff))
			if _, ok := allowedGatewayPolicyReasoningEfforts[normEff]; !ok || normEff != eff {
				return fmt.Errorf("relay_routes[%d].supported_reasoning_efforts[%d] %q is invalid", i, j, eff)
			}
			supportedSet[normEff] = struct{}{}
		}
		if len(r.ReasoningEffortMap) > gatewayPolicyMaxRelayEfforts {
			return fmt.Errorf("relay_routes[%d].reasoning_effort_map exceeds %d entries", i, gatewayPolicyMaxRelayEfforts)
		}
		for k, v := range r.ReasoningEffortMap {
			nk := strings.ToLower(strings.TrimSpace(k))
			nv := strings.ToLower(strings.TrimSpace(v))
			if _, ok := allowedGatewayPolicyReasoningEfforts[nk]; !ok || nk != k {
				return fmt.Errorf("relay_routes[%d].reasoning_effort_map key %q is invalid", i, k)
			}
			if _, ok := allowedGatewayPolicyReasoningEfforts[nv]; !ok || nv != v {
				return fmt.Errorf("relay_routes[%d].reasoning_effort_map target %q is invalid", i, v)
			}
			if len(supportedSet) > 0 {
				if _, ok := supportedSet[nv]; !ok {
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
	// Check aliases in a second pass so a primary route ID always wins and
	// cross-route collisions are rejected deterministically.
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
			if lower == "default" || strings.HasPrefix(lower, "malibu/") || isPoolScopedPolicyKey(lower) {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q is reserved", i, j, rawAlias)
			}
			if mappedCanon, inPub := pubIDs[strings.TrimPrefix(lower, "malibu/")]; inPub && mappedCanon != owner {
				return fmt.Errorf("relay_routes[%d].aliases[%d] %q collides with public_model_ids entry for %q", i, j, rawAlias, mappedCanon)
			}
			aliasNorm := billing.NormalizeModelKeyWithOverlay(rawAlias, pubIDs)
			if aliasNorm == "" || aliasNorm == "default" || isPoolScopedPolicyKey(aliasNorm) {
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
			if norm := billing.NormalizeModelKeyWithOverlay(tok, pubIDs); norm != "" {
				seenNorm[norm] = owner
			}
		}
	}
	for i, r := range routes {
		if !gatewayPolicyRoutedKeyPattern.MatchString(r.ID) || r.ID == "default" || strings.HasPrefix(r.ID, "malibu/") || isPoolScopedPolicyKey(r.ID) || hasUnsafePolicyText(r.ID, false) {
			return fmt.Errorf("video_relay_routes[%d].id %q is invalid", i, r.ID)
		}
		norm := billing.NormalizeModelKeyWithOverlay(r.ID, pubIDs)
		if norm == "" || norm != r.ID || norm == "default" || isPoolScopedPolicyKey(norm) {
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
			if sec < 1 || sec > gatewayPolicyMaxVideoSeconds {
				return fmt.Errorf("video_relay_routes[%d].seconds[%d] %d must be in 1..%d", i, j, sec, gatewayPolicyMaxVideoSeconds)
			}
			if _, dup := seenSeconds[sec]; dup {
				return fmt.Errorf("video_relay_routes[%d].seconds[%d] %d is listed twice", i, j, sec)
			}
			seenSeconds[sec] = struct{}{}
		}
		if r.TimeoutSeconds < 0 || r.TimeoutSeconds > gatewayPolicyMaxVideoTimeoutSec {
			return fmt.Errorf("video_relay_routes[%d].timeout_s must be in 0..%d", i, gatewayPolicyMaxVideoTimeoutSec)
		}
		if r.ContentTTLSeconds != 0 && (r.ContentTTLSeconds < gatewayPolicyMinVideoContentTTLSec || r.ContentTTLSeconds > gatewayPolicyMaxVideoContentTTLSec) {
			return fmt.Errorf("video_relay_routes[%d].content_ttl_s must be 0 or in %d..%d", i, gatewayPolicyMinVideoContentTTLSec, gatewayPolicyMaxVideoContentTTLSec)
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
			if lower == "default" || strings.HasPrefix(lower, "malibu/") || isPoolScopedPolicyKey(lower) {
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
			aliasNorm := billing.NormalizeModelKeyWithOverlay(rawAlias, pubIDs)
			if aliasNorm == "" || aliasNorm == "default" || isPoolScopedPolicyKey(aliasNorm) {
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

// ValidateGatewayPolicyAgainstFeeds rejects dynamic routed_rate_card,
// public_model_ids, and relay_routes entries that collide with native
// autotune-candidates.json, signed rate-card.json, rewards.rate_card, or
// conflicting static billing.routed_rate_card rows.
func ValidateGatewayPolicyAgainstFeeds(
	snap *GatewayPolicySnapshot,
	feeds AutotuneFeeds,
	rewardsRateCard map[string]config.RateCardEntry,
	staticRouted config.RoutedRateCard,
) error {
	if snap == nil {
		return nil
	}
	if len(snap.RoutedRateCard) > 0 {
		if err := ValidateRoutedRateCardAgainstFeeds(feeds, snap.RoutedRateCard, rewardsRateCard); err != nil {
			return fmt.Errorf("gateway_policy: %w", err)
		}
		for key, dynEntry := range snap.RoutedRateCard {
			if staticEntry, exists := staticRouted[key]; exists && !config.RoutedRateCardEntryIdentical(dynEntry, staticEntry) {
				return fmt.Errorf("gateway_policy.routed_rate_card[%q]: conflicts with static billing.routed_rate_card row", key)
			}
		}
	}
	if len(snap.PublicModelIDs) == 0 && len(snap.RelayRoutes) == 0 && len(snap.VideoRelayRoutes) == 0 {
		return nil
	}
	candidateKeys := make(map[string]string)
	addKey := func(target map[string]string, token, source string) {
		token = strings.ToLower(strings.TrimSpace(token))
		if token == "" || token == "default" {
			return
		}
		target[token] = source
		if norm := billing.NormalizeModelKey(token); norm != "" && norm != "default" {
			target[norm] = source
		}
		if aliasTarget, ok := billing.ExactModelKeyAlias(token); ok && aliasTarget != "" && aliasTarget != "default" {
			target[aliasTarget] = source
		}
		for _, alias := range billing.ModelAliases(token) {
			target[alias] = source
		}
	}
	if feeds.autotuneCandidatesEnabled() {
		var catalog candidateCatalogFeed
		if err := decodeStrictJSON(feeds.AutotuneCandidatesJSON, &catalog); err != nil {
			return fmt.Errorf("gateway_policy: malformed autotune-candidates feed: %w", err)
		}
		for key, row := range catalog.Rows {
			addKey(candidateKeys, key, key)
			if row.ModelID != "" {
				addKey(candidateKeys, row.ModelID, key)
			}
		}
	}
	nativePubKeys := make(map[string]string)
	if feeds.rateCardEnabled() {
		var feed rateCardFeed
		if err := decodeStrictJSON(feeds.RateCardJSON, &feed); err != nil {
			return fmt.Errorf("gateway_policy: malformed signed rate-card feed: %w", err)
		}
		for key := range feed.Rows {
			addKey(nativePubKeys, key, key)
		}
	}
	for key := range rewardsRateCard {
		addKey(nativePubKeys, key, key)
	}
	for pub, canon := range snap.PublicModelIDs {
		if src, hit := candidateKeys[pub]; hit {
			return fmt.Errorf("gateway_policy.public_model_ids[%q]: collides with native catalog model %q", pub, src)
		}
		canonNorm := billing.NormalizeModelKey(canon)
		if src, hit := candidateKeys[canon]; hit {
			return fmt.Errorf("gateway_policy.public_model_ids[%q]: canonical key %q collides with native catalog model %q", pub, canon, src)
		}
		if src, hit := candidateKeys[canonNorm]; hit {
			return fmt.Errorf("gateway_policy.public_model_ids[%q]: canonical key %q collides with native catalog model %q", pub, canon, src)
		}
		if src, hit := nativePubKeys[pub]; hit {
			return fmt.Errorf("gateway_policy.public_model_ids[%q]: collides with existing rate-card key %q", pub, src)
		}
		if src, hit := nativePubKeys[canon]; hit {
			return fmt.Errorf("gateway_policy.public_model_ids[%q]: canonical key %q collides with existing rate-card key %q", pub, canon, src)
		}
		if src, hit := nativePubKeys[canonNorm]; hit {
			return fmt.Errorf("gateway_policy.public_model_ids[%q]: canonical key %q collides with existing rate-card key %q", pub, canon, src)
		}
	}
	for i, r := range snap.RelayRoutes {
		for _, tok := range append([]string{r.ID}, r.Aliases...) {
			low := strings.ToLower(strings.TrimSpace(tok))
			norm := billing.NormalizeModelKey(low)
			if src, hit := candidateKeys[low]; hit {
				return fmt.Errorf("gateway_policy.relay_routes[%d] (%q): collides with native catalog model %q", i, tok, src)
			}
			if src, hit := candidateKeys[norm]; hit {
				return fmt.Errorf("gateway_policy.relay_routes[%d] (%q): collides with native catalog model %q", i, tok, src)
			}
			if src, hit := nativePubKeys[low]; hit {
				return fmt.Errorf("gateway_policy.relay_routes[%d] (%q): collides with existing rate-card key %q", i, tok, src)
			}
			if src, hit := nativePubKeys[norm]; hit {
				return fmt.Errorf("gateway_policy.relay_routes[%d] (%q): collides with existing rate-card key %q", i, tok, src)
			}
		}
	}
	for i, r := range snap.VideoRelayRoutes {
		for _, tok := range append([]string{r.ID}, r.Aliases...) {
			low := strings.ToLower(strings.TrimSpace(tok))
			norm := billing.NormalizeModelKey(low)
			if src, hit := candidateKeys[low]; hit {
				return fmt.Errorf("gateway_policy.video_relay_routes[%d] (%q): collides with native catalog model %q", i, tok, src)
			}
			if src, hit := candidateKeys[norm]; hit {
				return fmt.Errorf("gateway_policy.video_relay_routes[%d] (%q): collides with native catalog model %q", i, tok, src)
			}
			if src, hit := nativePubKeys[low]; hit {
				return fmt.Errorf("gateway_policy.video_relay_routes[%d] (%q): collides with existing rate-card key %q", i, tok, src)
			}
			if src, hit := nativePubKeys[norm]; hit {
				return fmt.Errorf("gateway_policy.video_relay_routes[%d] (%q): collides with existing rate-card key %q", i, tok, src)
			}
		}
	}
	return nil
}

// ValidateGatewayPolicySnapshot checks snap against the server's currently
// active autotune feeds, rewards.rate_card, and static billing.routed_rate_card.
func (s *Server) ValidateGatewayPolicySnapshot(snap *GatewayPolicySnapshot) error {
	if s == nil || snap == nil {
		return nil
	}
	s.economicsMu.RLock()
	feeds := s.autotuneFeedsSnapshot()
	s.billingMu.RLock()
	cfg := s.billingCfg
	staticRouted := s.routedRateCard
	s.billingMu.RUnlock()
	s.economicsMu.RUnlock()
	return ValidateGatewayPolicyAgainstFeeds(snap, feeds, cfg.RateCard, staticRouted)
}

func isPoolScopedPolicyKey(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return poolmanifest.IsPoolModelID(lower) || lower == "pool" || strings.HasPrefix(lower, "pool:") || strings.Contains(lower, "/pool/") || strings.HasSuffix(lower, "/pool")
}

// WithGatewayPolicy initializes the server with a pre-verified signed gateway
// policy snapshot for GET /internal/gateway-policy.
func WithGatewayPolicy(snap *GatewayPolicySnapshot) Option {
	return func(s *Server) {
		if snap != nil {
			s.SetGatewayPolicy(snap)
		}
	}
}

// SetGatewayPolicy atomically replaces the served /internal/gateway-policy snapshot,
// syncs the billing store's dynamic public_model_ids overlay under economicsMu,
// and invalidates the cached rate-card lookup index.
func (s *Server) SetGatewayPolicy(snap *GatewayPolicySnapshot) {
	if s == nil {
		return
	}
	s.economicsMu.Lock()
	s.gatewayPolicy.Store(snap)
	s.billingMu.RLock()
	store := s.billing
	s.billingMu.RUnlock()
	if store != nil {
		if snap != nil {
			store.SetPublicModelIDsOverlay(snap.PublicModelIDs)
		} else {
			store.SetPublicModelIDsOverlay(nil)
		}
	}
	s.economicsMu.Unlock()
	s.rateCardIndexMu.Lock()
	s.rateCardIndex = nil
	s.rateCardIndexMu.Unlock()
}

// CommitGatewayPolicy atomically enforces monotonic version/SHA CAS, optional
// feed & static-routed parity checks, persists a billing_config_snapshots row
// whenever the effective routed rate card changes (outside economicsMu with a
// bounded timeout so SQLite writes never stall hot-path economics readers),
// swaps the active policy and billing overlay under economicsMu.Lock(), and
// invalidates rateCardIndex.
func (s *Server) CommitGatewayPolicy(snap *GatewayPolicySnapshot, validateFeeds bool) error {
	if s == nil || snap == nil {
		return errors.New("gateway_policy snapshot is nil")
	}
	const maxAttempts = 2
	for attempt := 0; attempt < maxAttempts; attempt++ {
		s.economicsMu.RLock()
		cur := s.gatewayPolicy.Load()
		feeds := s.autotuneFeedsSnapshot()
		s.billingMu.RLock()
		store := s.billing
		cfg := s.billingCfg
		staticRouted := s.routedRateCard
		prevSnapID := s.billingSnapshotID
		s.billingMu.RUnlock()
		s.economicsMu.RUnlock()

		if cur != nil {
			if snap.Version < cur.Version {
				return fmt.Errorf("gateway_policy version rollback: got %d < active %d", snap.Version, cur.Version)
			}
			if snap.Version == cur.Version && snap.SHA256 != cur.SHA256 {
				return fmt.Errorf("gateway_policy version conflict: version %d sha256 %s != active %s", snap.Version, snap.SHA256, cur.SHA256)
			}
		}
		if validateFeeds {
			if err := ValidateGatewayPolicyAgainstFeeds(snap, feeds, cfg.RateCard, staticRouted); err != nil {
				return err
			}
		}

		var newSnapshotID int64
		if store != nil && store.HasDB() {
			prevEff := effectiveRoutedRateCard(staticRouted, cur)
			nextEff := effectiveRoutedRateCard(staticRouted, snap)
			if nextEff.Digest() != prevEff.Digest() {
				effCfg := billing.EffectiveRewardsConfig(cfg, nextEff)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				id, err := store.InsertConfigSnapshot(ctx, effCfg, snap.LoadedAt)
				cancel()
				if err != nil {
					return fmt.Errorf("gateway_policy: persist billing snapshot: %w", err)
				}
				newSnapshotID = id
			}
		}

		s.economicsMu.Lock()
		curNow := s.gatewayPolicy.Load()
		s.billingMu.RLock()
		storeNow := s.billing
		snapIDNow := s.billingSnapshotID
		staticNow := s.routedRateCard
		s.billingMu.RUnlock()
		if curNow != cur || storeNow != store || snapIDNow != prevSnapID || staticNow.Digest() != staticRouted.Digest() {
			s.economicsMu.Unlock()
			continue
		}
		s.gatewayPolicy.Store(snap)
		if newSnapshotID > 0 {
			s.billingMu.Lock()
			s.billingSnapshotID = newSnapshotID
			s.billingMu.Unlock()
		}
		if store != nil {
			store.SetPublicModelIDsOverlay(snap.PublicModelIDs)
		}
		s.economicsMu.Unlock()
		s.rateCardIndexMu.Lock()
		s.rateCardIndex = nil
		s.rateCardIndexMu.Unlock()
		return nil
	}
	return errors.New("gateway_policy commit conflicted with concurrent economics reload; retrying next poll")
}

// CurrentPublicModelIDsOverlay returns the active dynamic public_model_ids
// map, or nil when no signed gateway policy overlay is active.
func (s *Server) CurrentPublicModelIDsOverlay() map[string]string {
	if s == nil {
		return nil
	}
	snap := s.gatewayPolicy.Load()
	if snap == nil || len(snap.PublicModelIDs) == 0 {
		return nil
	}
	return snap.PublicModelIDs
}

// CurrentGatewayPolicy returns the currently served /internal/gateway-policy snapshot.
func (s *Server) CurrentGatewayPolicy() *GatewayPolicySnapshot {
	if s == nil {
		return nil
	}
	return s.gatewayPolicy.Load()
}

func gatewayPolicyPublicModelAliasFrom(snap *GatewayPolicySnapshot, model string) string {
	if snap == nil || len(snap.PublicModelIDs) == 0 {
		return ""
	}
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "malibu/")
	return snap.PublicModelIDs[trimmed]
}

func (s *Server) gatewayPolicyPublicModelAlias(model string) string {
	return gatewayPolicyPublicModelAliasFrom(s.CurrentGatewayPolicy(), model)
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

func (s *Server) handleInternalGatewayPolicy(w http.ResponseWriter, r *http.Request) {
	if !s.internalBearerAuthorizedFull(r.Header, r.RemoteAddr, r.URL.Path) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Internal gateway policy requires coordinator authorization")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Authorization")
	snap := s.CurrentGatewayPolicy()
	if snap == nil {
		writeError(w, http.StatusNotFound, "gateway_policy_not_configured", "No runtime gateway policy is configured")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(GatewayPolicyEnvelope{
		PolicyBase64:    snap.PolicyBase64,
		KeyID:           snap.KeyID,
		SignatureBase64: snap.SignatureBase64,
	})
}
