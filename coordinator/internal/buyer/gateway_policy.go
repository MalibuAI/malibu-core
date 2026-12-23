package buyer

import (
	"bytes"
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
)

var (
	gatewayPolicyPublicIDPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	gatewayPolicyCanonicalKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,255}$`)
)

const (
	GatewayPolicySchemaV1        = "macprovider.gateway-policy.v1"
	GatewayPolicySignatureDomain = "macprovider.gateway-policy.v1\n"

	maxGatewayPolicyBytes      = 256 << 10
	maxGatewayPolicySigBytes   = 16 << 10
	gatewayPolicyMaxFutureSkew = 5 * time.Minute
	maxGatewayPolicyMapEntries = 256
)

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
	PolicyBase64    string
	KeyID           string
	SignatureBase64 string
	Version         int64
	SHA256          string
	LoadedAt        time.Time
	PublicModelIDs  map[string]string
}

type gatewayPolicySidecar struct {
	KeyID           string `json:"key_id"`
	SignatureBase64 string `json:"signature_base64"`
}

type gatewayPolicyDocument struct {
	SchemaVersion  string                    `json:"schema_version"`
	Version        int64                     `json:"version"`
	GeneratedAt    string                    `json:"generated_at"`
	ExpiresAt      string                    `json:"expires_at,omitempty"`
	Limits         *gatewayPolicyLimits      `json:"limits,omitempty"`
	Quotas         *gatewayPolicyQuotas      `json:"quotas,omitempty"`
	Capacity       *gatewayPolicyCapacity    `json:"capacity,omitempty"`
	Retry503       *gatewayPolicyRetry503    `json:"retry_503,omitempty"`
	Routing        *gatewayPolicyRouting     `json:"routing,omitempty"`
	Timeouts       *gatewayPolicyTimeouts    `json:"timeouts,omitempty"`
	Auth           *gatewayPolicyAuthSection `json:"auth,omitempty"`
	PublicModelIDs map[string]string         `json:"public_model_ids,omitempty"`
	DemandModelIDs []string                  `json:"demand_model_ids,omitempty"`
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
	if len(doc.PublicModelIDs) > 0 {
		pubIDs = make(map[string]string, len(doc.PublicModelIDs))
		for k, v := range doc.PublicModelIDs {
			pubIDs[k] = v
		}
	}
	return &GatewayPolicySnapshot{
		PolicyBase64:    base64.StdEncoding.EncodeToString(raw),
		KeyID:           sidecar.KeyID,
		SignatureBase64: sidecar.SignatureBase64,
		Version:         doc.Version,
		SHA256:          sumHex,
		LoadedAt:        now.UTC(),
		PublicModelIDs:  pubIDs,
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
		if !gatewayPolicyCanonicalKeyPattern.MatchString(canon) || canon == "default" || isPoolScopedPolicyKey(canon) {
			return fmt.Errorf("public_model_ids[%q]: invalid canonical key %q", pub, canon)
		}
		if billing.PublicModelIDFor(pub) != "" || billing.NormalizeModelKey(pub) != pub || billing.PublicModelIDFor(canon) != "" {
			return fmt.Errorf("public_model_ids[%q]: cannot override existing compiled/signed native key", pub)
		}
		if prevPub, dup := seenCanon[canon]; dup {
			return fmt.Errorf("public_model_ids: canonical key %q mapped by both %q and %q", canon, prevPub, pub)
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
	return nil
}

func isPoolScopedPolicyKey(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return lower == "pool" || strings.HasPrefix(lower, "pool/") || strings.Contains(lower, "/pool/") || strings.HasSuffix(lower, "/pool")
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

// SetGatewayPolicy atomically replaces the served /internal/gateway-policy snapshot.
func (s *Server) SetGatewayPolicy(snap *GatewayPolicySnapshot) {
	if s == nil {
		return
	}
	s.gatewayPolicy.Store(snap)
}

// CurrentGatewayPolicy returns the currently served /internal/gateway-policy snapshot.
func (s *Server) CurrentGatewayPolicy() *GatewayPolicySnapshot {
	if s == nil {
		return nil
	}
	return s.gatewayPolicy.Load()
}

func (s *Server) gatewayPolicyPublicModelAlias(model string) string {
	snap := s.CurrentGatewayPolicy()
	if snap == nil || len(snap.PublicModelIDs) == 0 {
		return ""
	}
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "malibu/")
	return snap.PublicModelIDs[trimmed]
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
			childMixed := !allowMixedCaseKeys && (key == "model_max_output_tokens" || key == "model_shared_concurrency" || key == "public_model_ids")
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
