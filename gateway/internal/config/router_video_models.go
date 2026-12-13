package config

import (
	"fmt"
	"net/url"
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
		if id == "" || id != strings.ToLower(id) || strings.EqualFold(id, "default") || IsPoolModelID(id) {
			return fmt.Errorf("%s.id must be a lowercase model id", field)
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
		if m.TimeoutSeconds < 0 || m.TimeoutSeconds > MaxVideoModelTimeoutSeconds {
			return fmt.Errorf("%s.timeout_s must be in [0, %d]", field, MaxVideoModelTimeoutSeconds)
		}
		if m.ContentTTLSeconds != 0 && (m.ContentTTLSeconds < MinVideoContentTTLSeconds || m.ContentTTLSeconds > MaxVideoContentTTLSeconds) {
			return fmt.Errorf("%s.content_ttl_s must be 0 or in [%d, %d]", field, MinVideoContentTTLSeconds, MaxVideoContentTTLSeconds)
		}
	}
	return nil
}
