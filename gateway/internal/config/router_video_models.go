package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// RouterBackendVideoModelConfig is one routed asynchronous video model
// (SPEC-006-R033). The upstream speaks the OpenAI videos API: create, poll
// by id, download content, delete.
type RouterBackendVideoModelConfig struct {
	// ID is the buyer-facing model id; it must match a media_rate_card key.
	ID string `yaml:"id" json:"id"`
	// UpstreamID is the model name sent upstream.
	UpstreamID string   `yaml:"upstream_id" json:"upstream_id"`
	Aliases    []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	OwnedBy    string   `yaml:"owned_by,omitempty" json:"owned_by,omitempty"`
	// BaseURL and APIKey default to router_backend.base_url / api_key.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKey  string `yaml:"api_key,omitempty" json:"-"`
	// Sizes lists the accepted resolutions (media rate card resolutions);
	// the first is the default when a request omits size.
	Sizes []string `yaml:"sizes" json:"sizes"`
	// Seconds lists the accepted durations; the first is the default.
	Seconds []int `yaml:"seconds" json:"seconds"`
	// TimeoutSeconds bounds one job from admission to its upstream result
	// (default 1800, max 14400, far below the 6 h media hold reap age).
	TimeoutSeconds int `yaml:"timeout_s,omitempty" json:"timeout_s,omitempty"`
	// ContentTTLSeconds, when set, is how long a completed job's content
	// stays downloadable if the upstream reports no expires_at; set it below
	// the upstream's real retention. 0 trusts the upstream's expires_at only.
	ContentTTLSeconds int `yaml:"content_ttl_s,omitempty" json:"content_ttl_s,omitempty"`
	// InputReference lets a create carry a start-frame image
	// (multipart input_reference). Default false: the upload is refused.
	// Enable only where the upstream bills image-to-video at the same price
	// as text-to-video, or reprice the media rate card first.
	InputReference bool `yaml:"input_reference,omitempty" json:"input_reference,omitempty"`
	// InputReferenceMode is how the upstream takes the start frame, always
	// as an https URL it downloads from the gateway: "form_url" (default;
	// multipart field input_reference=<url>) or "metadata_content" (JSON
	// body with metadata.content [{type: image_url, role: first_frame}]).
	InputReferenceMode string `yaml:"input_reference_mode,omitempty" json:"input_reference_mode,omitempty"`
	// EndReference lets a create carry an end-frame image (multipart
	// end_reference), alone or with a start frame. It needs
	// InputReference: the end frame uses the same memory store, serving
	// route and fail-closed guardrails. The upstream receives it as the
	// multipart field end_reference=<url> (form_url) or as a
	// metadata.content item with role last_frame (metadata_content).
	// Default false: the upload is refused.
	EndReference bool `yaml:"end_reference,omitempty" json:"end_reference,omitempty"`
	// VideoInput lets a create carry an input video clip for
	// video-to-video (multipart input_video, a video-only MP4 or MOV). The gateway
	// measures the clip's duration itself and bills
	// ceil(duration) seconds, which must be one of Seconds; a client
	// seconds field must match or be omitted. The clip uses its own memory
	// store (router_backend.video_input_max_bytes and
	// video_input_max_total_bytes), the start-frame serving route and the
	// same fail-closed relay guardrails. It cannot be combined with
	// input_reference or end_reference in one create. Default false: the
	// upload is refused.
	VideoInput bool `yaml:"video_input,omitempty" json:"video_input,omitempty"`
	// AllowedAccounts, when non-empty, restricts discovery and invocation of
	// this model strictly to the listed account IDs. Empty allows any account.
	AllowedAccounts []string `yaml:"allowed_accounts,omitempty" json:"allowed_accounts,omitempty"`
	// BuyerRef requires the per-account buyer reference on this model's
	// creates: config validation fails unless the model's effective base
	// is listed in router_backend.video_relay_base_urls and the buyer
	// reference secret is set (at least 32 bytes). Relay targets get the
	// reference whenever the secret is valid; this flag makes a missing
	// secret or base list a startup error instead of a runtime refusal.
	BuyerRef bool `yaml:"buyer_ref,omitempty" json:"buyer_ref,omitempty"`
}

// IsRestricted reports whether the model is restricted to specific accounts.
func (m RouterBackendVideoModelConfig) IsRestricted() bool {
	return len(m.AllowedAccounts) > 0
}

// AllowsAccount reports whether accountID is permitted to discover and call this model.
func (m RouterBackendVideoModelConfig) AllowsAccount(accountID string) bool {
	return allowsMediaAccount(m.AllowedAccounts, accountID)
}

// Start-frame (input_reference) memory guardrails. Uploads live only in
// gateway memory, so their total is capped well below the TEE's RAM.
const (
	InputReferenceModeFormURL         = "form_url"
	InputReferenceModeMetadataContent = "metadata_content"

	MaxVideoInputReferenceBytes          = 10 << 20
	DefaultVideoInputReferenceTotalBytes = 64 << 20
	MaxVideoInputReferenceTotalBytes     = 128 << 20
)

// InputReferenceModeOrDefault returns the effective upstream mode.
func (m RouterBackendVideoModelConfig) InputReferenceModeOrDefault() string {
	if strings.TrimSpace(m.InputReferenceMode) == "" {
		return InputReferenceModeFormURL
	}
	return m.InputReferenceMode
}

// VideoInputReferenceTotalBytes returns the effective memory budget for
// held start frames across all accounts.
func (rb RouterBackendConfig) VideoInputReferenceTotalBytes() int64 {
	if rb.VideoInputReferenceMaxTotalBytes <= 0 {
		return DefaultVideoInputReferenceTotalBytes
	}
	return rb.VideoInputReferenceMaxTotalBytes
}

// Input video clip (video_input) memory guardrails. Clips live only in
// gateway memory, in their own budget so they never starve start frames.
const (
	MinVideoInputBytes          = 1 << 20
	MaxVideoInputBytes          = 50 << 20
	DefaultVideoInputTotalBytes = 192 << 20
	MaxVideoInputTotalBytes     = 512 << 20
	// VideoInputReadChunk is the gateway's read chunk: a clip being read
	// reserves its cap plus one chunk.
	VideoInputReadChunk = 256 << 10
)

// VideoInputClipBytes returns the effective per-clip byte cap.
func (rb RouterBackendConfig) VideoInputClipBytes() int64 {
	if rb.VideoInputMaxBytes <= 0 {
		return MaxVideoInputBytes
	}
	return rb.VideoInputMaxBytes
}

// VideoInputTotalBytes returns the effective memory budget for held input
// video clips across all accounts.
func (rb RouterBackendConfig) VideoInputTotalBytes() int64 {
	if rb.VideoInputMaxTotalBytes <= 0 {
		return DefaultVideoInputTotalBytes
	}
	return rb.VideoInputMaxTotalBytes
}

// Start-frame pixel bounds: width and height are each capped, read from
// the image header before the frame is accepted.
const (
	DefaultVideoInputReferenceMaxDimension = 4096
	MinVideoInputReferenceMaxDimension     = 256
	MaxVideoInputReferenceMaxDimension     = 8192
)

// VideoInputReferenceDimension returns the effective per-side pixel cap
// for start frames.
func (rb RouterBackendConfig) VideoInputReferenceDimension() int {
	if rb.VideoInputReferenceMaxDimension <= 0 {
		return DefaultVideoInputReferenceMaxDimension
	}
	return rb.VideoInputReferenceMaxDimension
}

// Relay buyer reference (SPEC-006-R033): a keyed, non-reversible
// per-account reference sent to relay video upstreams on create.
const (
	EnvVideoRelayBaseURLs       = "MALIBU_RELAY_BASE_URLS"
	EnvVideoBuyerRefSecret      = "MALIBU_RELAY_BUYER_REF_SECRET"
	MinVideoBuyerRefSecretBytes = 32
)

// resolveVideoRelayEnv fills the relay base list and buyer reference
// secret from the environment when the config leaves them unset, and
// expands an explicit env: reference (an empty value means not set).
func (rb *RouterBackendConfig) resolveVideoRelayEnv() error {
	if rb.VideoBuyerRefSecret == "" {
		rb.VideoBuyerRefSecret = os.Getenv(EnvVideoBuyerRefSecret)
	} else {
		v, err := resolveOptionalEnvValue("router_backend.video_buyer_ref_secret", rb.VideoBuyerRefSecret)
		if err != nil {
			return err
		}
		rb.VideoBuyerRefSecret = v
	}
	if len(rb.VideoRelayBaseURLs) == 0 {
		rb.VideoRelayBaseURLs = SplitVideoRelayBaseURLs(os.Getenv(EnvVideoRelayBaseURLs))
	}
	return nil
}

// SplitVideoRelayBaseURLs parses a comma-separated base list, dropping
// blank entries.
func SplitVideoRelayBaseURLs(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// IsVideoRelayBase reports whether base is exactly one of the configured
// relay bases (scheme, host and path prefix, after NormalizeVideoBaseURL).
// The host alone never decides it.
func (rb RouterBackendConfig) IsVideoRelayBase(base string) bool {
	n := NormalizeVideoBaseURL(base)
	if n == "" {
		return false
	}
	for _, r := range rb.VideoRelayBaseURLs {
		if NormalizeVideoBaseURL(r) == n {
			return true
		}
	}
	return false
}

// LooksLikeVideoRelayBase reports a base whose path names a relay route.
// It is used only to fail closed (no start frames to such a base unless it
// is a listed relay base), never to decide where the reference is sent.
func LooksLikeVideoRelayBase(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(u.Path)+"/", "/_relay/")
}

// VideoBuyerRefKey returns the buyer reference secret when it is usable:
// at least MinVideoBuyerRefSecretBytes bytes, no leading or trailing
// whitespace (two gateways whose env files differ only in whitespace would
// give one account two references), and not one repeated byte. An unusable
// secret counts as missing.
func (rb RouterBackendConfig) VideoBuyerRefKey() ([]byte, bool) {
	s := rb.VideoBuyerRefSecret
	if len(s) < MinVideoBuyerRefSecretBytes || strings.TrimSpace(s) != s || strings.Count(s, s[:1]) == len(s) {
		return nil, false
	}
	return []byte(s), true
}

// VideoBuyerRefFingerprint is a short, non-secret id of the usable secret
// (the first 8 hex digits of SHA-256 over "fingerprint:" + secret), logged
// at startup so gateways that must share the secret can be compared.
func (rb RouterBackendConfig) VideoBuyerRefFingerprint() (string, bool) {
	key, ok := rb.VideoBuyerRefKey()
	if !ok {
		return "", false
	}
	sum := sha256.Sum256(append([]byte("fingerprint:"), key...))
	return hex.EncodeToString(sum[:])[:8], true
}

// MaxVideoModelSeconds mirrors the coordinator's MaxMediaVideoSeconds.
const MaxVideoModelSeconds = 3600

// MaxVideoModelTimeoutSeconds keeps every video job, and the closes that
// follow it, well inside the media hold reap age (6 h).
const MaxVideoModelTimeoutSeconds = 4 * 3600

// Bounds for content_ttl_s: at least 8 hours, which outlasts the
// coordinator's 6-hour media hold reap plus the gateway's 15-minute expiry
// margin, so content cannot expire before the latest moment a decided job
// can still be charged; at most the 30-day job retention.
const (
	MinVideoContentTTLSeconds = 8 * 3600
	MaxVideoContentTTLSeconds = 30 * 24 * 3600
)

const defaultVideoModelTimeoutSeconds = 1800

// Video job caps: jobs that are not yet terminal, counted across every
// gateway instance sharing gateway.db.
const (
	DefaultVideoActivePerAccount = 2
	MaxVideoActivePerAccount     = 16
	DefaultVideoActiveJobs       = 32
	MaxVideoActiveJobs           = 256
	// Creates per account per hour, counted across gateways.
	DefaultVideoCreatesPerHour = 30
	MaxVideoCreatesPerHour     = 1000
)

// VideoCreatesPerHour returns the effective per-account hourly create cap.
func (rb RouterBackendConfig) VideoCreatesPerHour() int {
	if rb.VideoMaxCreatesPerHour <= 0 {
		return DefaultVideoCreatesPerHour
	}
	return rb.VideoMaxCreatesPerHour
}

// Timeout returns the effective job timeout in seconds.
func (m RouterBackendVideoModelConfig) Timeout() int {
	if m.TimeoutSeconds <= 0 {
		return defaultVideoModelTimeoutSeconds
	}
	return m.TimeoutSeconds
}

// HasSize reports whether size (normalized) is accepted.
func (m RouterBackendVideoModelConfig) HasSize(size string) bool { return containsToken(m.Sizes, size) }

// HasSeconds reports whether a duration is accepted.
func (m RouterBackendVideoModelConfig) HasSeconds(sec int) bool {
	for _, s := range m.Seconds {
		if s == sec {
			return true
		}
	}
	return false
}

// VideoActivePerAccount returns the effective per-account active job cap.
func (rb RouterBackendConfig) VideoActivePerAccount() int {
	if rb.VideoMaxActivePerAccount <= 0 {
		return DefaultVideoActivePerAccount
	}
	return rb.VideoMaxActivePerAccount
}

// VideoActiveJobs returns the effective active job cap.
func (rb RouterBackendConfig) VideoActiveJobs() int {
	if rb.VideoMaxActive <= 0 {
		return DefaultVideoActiveJobs
	}
	return rb.VideoMaxActive
}

// ValidateRouterBackendVideoModels fails closed on anything the video
// handler or the media billing lane could misread.
// NormalizeVideoBaseURL is the form a video job stores its upstream base
// in: scheme and host lowercased, no trailing slash. Jobs are matched to
// credentials by it, so equivalent spellings of one base match.
func NormalizeVideoBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else if scheme == "http" {
		host = strings.TrimSuffix(host, ":80")
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/")
}

func ValidateRouterBackendVideoModels(rb RouterBackendConfig) error {
	if rb.VideoMaxActivePerAccount < 0 || rb.VideoMaxActivePerAccount > MaxVideoActivePerAccount {
		return fmt.Errorf("router_backend.video_max_active_per_account must be in [0, %d]", MaxVideoActivePerAccount)
	}
	if rb.VideoMaxActive < 0 || rb.VideoMaxActive > MaxVideoActiveJobs {
		return fmt.Errorf("router_backend.video_max_active must be in [0, %d]", MaxVideoActiveJobs)
	}
	if rb.VideoMaxCreatesPerHour < 0 || rb.VideoMaxCreatesPerHour > MaxVideoCreatesPerHour {
		return fmt.Errorf("router_backend.video_max_creates_per_hour must be in [0, %d]", MaxVideoCreatesPerHour)
	}
	if rb.VideoInputReferenceMaxTotalBytes < 0 || rb.VideoInputReferenceMaxTotalBytes > MaxVideoInputReferenceTotalBytes {
		return fmt.Errorf("router_backend.video_input_reference_max_total_bytes must be in [0, %d]", MaxVideoInputReferenceTotalBytes)
	}
	if t := rb.VideoInputReferenceTotalBytes(); t < MaxVideoInputReferenceBytes {
		return fmt.Errorf("router_backend.video_input_reference_max_total_bytes must be at least %d (one start frame)", MaxVideoInputReferenceBytes)
	}
	if b := rb.VideoInputMaxBytes; b != 0 && (b < MinVideoInputBytes || b > MaxVideoInputBytes) {
		return fmt.Errorf("router_backend.video_input_max_bytes must be 0 or in [%d, %d]", MinVideoInputBytes, MaxVideoInputBytes)
	}
	if rb.VideoInputMaxTotalBytes < 0 || rb.VideoInputMaxTotalBytes > MaxVideoInputTotalBytes {
		return fmt.Errorf("router_backend.video_input_max_total_bytes must be in [0, %d]", MaxVideoInputTotalBytes)
	}
	// A clip being read reserves its cap plus one read chunk (256 KiB).
	if rb.VideoInputTotalBytes() < rb.VideoInputClipBytes()+VideoInputReadChunk {
		return fmt.Errorf("router_backend.video_input_max_total_bytes must be at least video_input_max_bytes plus %d (one clip being read)", VideoInputReadChunk)
	}
	if d := rb.VideoInputReferenceMaxDimension; d != 0 && (d < MinVideoInputReferenceMaxDimension || d > MaxVideoInputReferenceMaxDimension) {
		return fmt.Errorf("router_backend.video_input_reference_max_dimension must be 0 or in [%d, %d]", MinVideoInputReferenceMaxDimension, MaxVideoInputReferenceMaxDimension)
	}
	// Relay base URLs are not echoed in errors: they name internal hosts.
	relayBases := map[string]bool{}
	for i, raw := range rb.VideoRelayBaseURLs {
		field := fmt.Sprintf("router_backend.video_relay_base_urls[%d]", i)
		if err := validateRouterBackendURL(raw, field); err != nil {
			return err
		}
		n := NormalizeVideoBaseURL(raw)
		if relayBases[n] {
			return fmt.Errorf("%s is listed twice", field)
		}
		relayBases[n] = true
	}
	seen := map[string]bool{}
	for _, m := range rb.ImageModels {
		for _, k := range append([]string{m.ID}, m.Aliases...) {
			seen[strings.ToLower(strings.TrimSpace(k))] = true
		}
	}
	// One key per upstream base: a job is polled and downloaded with the
	// key configured for the base it was created at, so two keys at one
	// base would make that choice ambiguous.
	keyByBase := map[string]string{}
	for i, m := range rb.VideoModels {
		field := fmt.Sprintf("router_backend.video_models[%d]", i)
		base, key := rb.BaseURL, rb.APIKey
		if strings.TrimSpace(m.BaseURL) != "" {
			base, key = m.BaseURL, m.APIKey
		}
		base = NormalizeVideoBaseURL(base)
		if prev, ok := keyByBase[base]; ok && prev != key {
			return fmt.Errorf("%s: video models at one base_url must use the same api_key", field)
		}
		keyByBase[base] = key
		id := strings.TrimSpace(m.ID)
		if id == "" || id != m.ID || id != strings.ToLower(id) || strings.EqualFold(id, "default") || IsPoolModelID(id) {
			return fmt.Errorf("%s.id must be a lowercase trimmed model id", field)
		}
		if strings.TrimSpace(m.UpstreamID) == "" {
			return fmt.Errorf("%s.upstream_id must be set", field)
		}
		for _, k := range append([]string{id}, m.Aliases...) {
			k = strings.ToLower(strings.TrimSpace(k))
			if k == "" {
				return fmt.Errorf("%s.aliases must not be empty", field)
			}
			// Requests have one leading "malibu/" stripped before matching, so
			// such a key could be listed in GET /v1/models but never matched.
			if strings.HasPrefix(k, "malibu/") || k == "default" {
				return fmt.Errorf("%s: model id or alias %q is reserved", field, k)
			}
			if seen[k] {
				return fmt.Errorf("%s: model id or alias %q is used twice", field, k)
			}
			seen[k] = true
		}
		if strings.TrimSpace(m.BaseURL) != "" {
			if err := validateRouterBackendURL(m.BaseURL, field+".base_url"); err != nil {
				return err
			}
			if strings.TrimSpace(m.APIKey) == "" {
				return fmt.Errorf("%s.api_key must be set with %s.base_url", field, field)
			}
		}
		if err := validateImageTokens(m.Sizes, field+".sizes"); err != nil {
			return err
		}
		switch m.InputReferenceMode {
		case "", InputReferenceModeFormURL, InputReferenceModeMetadataContent:
		default:
			return fmt.Errorf("%s.input_reference_mode must be %s or %s", field, InputReferenceModeFormURL, InputReferenceModeMetadataContent)
		}
		if m.EndReference && !m.InputReference {
			return fmt.Errorf("%s.end_reference requires input_reference: true", field)
		}
		if len(m.Seconds) == 0 {
			return fmt.Errorf("%s.seconds must list at least one duration", field)
		}
		dup := map[int]bool{}
		for _, s := range m.Seconds {
			if s < 1 || s > MaxVideoModelSeconds {
				return fmt.Errorf("%s.seconds: %d must be in [1, %d]", field, s, MaxVideoModelSeconds)
			}
			if dup[s] {
				return fmt.Errorf("%s.seconds: %d is listed twice", field, s)
			}
			dup[s] = true
		}
		if m.VideoInput {
			// A video-to-video model takes only a clip, and only through
			// a relay, which measures the clip again before it submits.
			if m.InputReference || m.EndReference {
				return fmt.Errorf("%s.video_input cannot be combined with input_reference or end_reference", field)
			}
			if !relayBases[base] {
				return fmt.Errorf("%s.video_input needs the model's base_url listed in router_backend.video_relay_base_urls (or %s)", field, EnvVideoRelayBaseURLs)
			}
			// The gateway bills a clip's measured length, so every whole
			// second between the shortest and longest must be sold.
			lo, hi := m.Seconds[0], m.Seconds[0]
			for _, s := range m.Seconds {
				lo, hi = min(lo, s), max(hi, s)
			}
			if hi-lo+1 != len(m.Seconds) {
				return fmt.Errorf("%s.video_input needs seconds to list every whole second from %d to %d", field, lo, hi)
			}
		}
		if m.TimeoutSeconds < 0 || m.TimeoutSeconds > MaxVideoModelTimeoutSeconds {
			return fmt.Errorf("%s.timeout_s must be in [0, %d]", field, MaxVideoModelTimeoutSeconds)
		}
		if m.ContentTTLSeconds != 0 && (m.ContentTTLSeconds < MinVideoContentTTLSeconds || m.ContentTTLSeconds > MaxVideoContentTTLSeconds) {
			return fmt.Errorf("%s.content_ttl_s must be 0 or in [%d, %d]", field, MinVideoContentTTLSeconds, MaxVideoContentTTLSeconds)
		}
		if err := validateMediaAllowedAccounts(m.AllowedAccounts, field+".allowed_accounts"); err != nil {
			return err
		}
		if m.BuyerRef {
			if !relayBases[base] {
				return fmt.Errorf("%s.buyer_ref needs the model's base_url listed in router_backend.video_relay_base_urls (or %s)", field, EnvVideoRelayBaseURLs)
			}
			if _, ok := rb.VideoBuyerRefKey(); !ok {
				return fmt.Errorf("%s.buyer_ref needs router_backend.video_buyer_ref_secret (or %s): at least %d bytes, no surrounding whitespace, not one repeated byte", field, EnvVideoBuyerRefSecret, MinVideoBuyerRefSecretBytes)
			}
		}
	}
	return nil
}
