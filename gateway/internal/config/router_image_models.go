package config

import (
	"fmt"
	"regexp"
	"strings"
)

// RouterBackendImageModelConfig is one routed image-generation model served
// on POST /v1/images/generations and /v1/images/edits (SPEC-006 §5.12). It
// is separate from the chat RouterBackendModelConfig: image models have no
// token limits, and the signed route snapshot does not carry them. Prices
// come from the coordinator's billing.media_rate_card (SPEC-005 §2.1e).
type RouterBackendImageModelConfig struct {
	// ID is the buyer-facing model id; it must match a media_rate_card key.
	ID string `yaml:"id" json:"id"`
	// UpstreamID is the model name sent upstream.
	UpstreamID string   `yaml:"upstream_id" json:"upstream_id"`
	Aliases    []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	OwnedBy    string   `yaml:"owned_by,omitempty" json:"owned_by,omitempty"`
	// BaseURL and APIKey default to router_backend.base_url / api_key.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKey  string `yaml:"api_key,omitempty" json:"-"`
	// Sizes and Qualities list the accepted tokens; the first entry of each
	// is the default when a request omits the field.
	Sizes     []string `yaml:"sizes" json:"sizes"`
	Qualities []string `yaml:"qualities" json:"qualities"`
	// MaxImages caps n (1..16, the media billing lane's limit).
	MaxImages int `yaml:"max_images" json:"max_images"`
	// Edits enables POST /v1/images/edits for this model.
	Edits bool `yaml:"edits,omitempty" json:"edits,omitempty"`
	// TimeoutSeconds bounds one upstream generation (default 120, max 600).
	TimeoutSeconds int `yaml:"timeout_s,omitempty" json:"timeout_s,omitempty"`
	// AllowedAccounts, when non-empty, restricts discovery and invocation of
	// this model strictly to the listed account IDs. Empty allows any account.
	AllowedAccounts []string `yaml:"allowed_accounts,omitempty" json:"allowed_accounts,omitempty"`
}

// IsRestricted reports whether the model is restricted to specific accounts.
func (m RouterBackendImageModelConfig) IsRestricted() bool {
	return len(m.AllowedAccounts) > 0
}

// AllowsAccount reports whether accountID is permitted to discover and call this model.
func (m RouterBackendImageModelConfig) AllowsAccount(accountID string) bool {
	return allowsMediaAccount(m.AllowedAccounts, accountID)
}

// MaxImageModelImages mirrors the coordinator's MaxMediaImagesPerRequest.
const MaxImageModelImages = 16

// MaxImageModelTimeoutSeconds keeps every image job far below the media
// hold reap age (6 h).
const MaxImageModelTimeoutSeconds = 600

const defaultImageModelTimeoutSeconds = 120

// DefaultImageJobConcurrency and MaxImageJobConcurrency bound image jobs in
// flight per gateway instance.
const (
	DefaultImageJobConcurrency = 4
	MaxImageJobConcurrency     = 64
)

// ImageJobConcurrency returns the effective image job cap.
func (rb RouterBackendConfig) ImageJobConcurrency() int {
	if rb.ImageMaxConcurrency <= 0 {
		return DefaultImageJobConcurrency
	}
	return rb.ImageMaxConcurrency
}

var imageTokenRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)

// NormalizeImageToken lowercases and trims a size, quality or option token
// the way the coordinator media rate card does.
func NormalizeImageToken(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

// Timeout returns the effective upstream timeout in seconds.
func (m RouterBackendImageModelConfig) Timeout() int {
	if m.TimeoutSeconds <= 0 {
		return defaultImageModelTimeoutSeconds
	}
	return m.TimeoutSeconds
}

// HasSize reports whether size (normalized) is accepted.
func (m RouterBackendImageModelConfig) HasSize(size string) bool {
	return containsToken(m.Sizes, size)
}

// HasQuality reports whether quality (normalized) is accepted.
func (m RouterBackendImageModelConfig) HasQuality(quality string) bool {
	return containsToken(m.Qualities, quality)
}

func containsToken(list []string, v string) bool {
	for _, t := range list {
		if t == v {
			return true
		}
	}
	return false
}

// ValidateRouterBackendImageModels fails closed on anything the image
// handler or the media billing lane could misread.
func ValidateRouterBackendImageModels(rb RouterBackendConfig) error {
	if rb.ImageMaxConcurrency < 0 || rb.ImageMaxConcurrency > MaxImageJobConcurrency {
		return fmt.Errorf("router_backend.image_max_concurrency must be in [0, %d]", MaxImageJobConcurrency)
	}
	seen := map[string]bool{}
	for i, m := range rb.ImageModels {
		field := fmt.Sprintf("router_backend.image_models[%d]", i)
		id := strings.TrimSpace(m.ID)
		if id == "" || id != m.ID || id != strings.ToLower(id) || strings.EqualFold(id, "default") || IsPoolModelID(id) {
			return fmt.Errorf("%s.id must be a lowercase trimmed model id", field)
		}
		if strings.TrimSpace(m.UpstreamID) == "" {
			return fmt.Errorf("%s.upstream_id must be set", field)
		}
		keys := append([]string{id}, m.Aliases...)
		for _, k := range keys {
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
		if err := validateImageTokens(m.Qualities, field+".qualities"); err != nil {
			return err
		}
		if m.MaxImages < 1 || m.MaxImages > MaxImageModelImages {
			return fmt.Errorf("%s.max_images must be in [1, %d]", field, MaxImageModelImages)
		}
		if m.TimeoutSeconds < 0 || m.TimeoutSeconds > MaxImageModelTimeoutSeconds {
			return fmt.Errorf("%s.timeout_s must be in [0, %d]", field, MaxImageModelTimeoutSeconds)
		}
		if err := validateMediaAllowedAccounts(m.AllowedAccounts, field+".allowed_accounts"); err != nil {
			return err
		}
	}
	return nil
}

const (
	maxMediaAllowedAccounts     = 64
	maxMediaAllowedAccountBytes = 256
)

func allowsMediaAccount(allowed []string, accountID string) bool {
	if len(allowed) == 0 {
		return true
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return false
	}
	for _, a := range allowed {
		if strings.TrimSpace(a) == accountID {
			return true
		}
	}
	return false
}

func validateMediaAllowedAccounts(list []string, field string) error {
	if len(list) > maxMediaAllowedAccounts {
		return fmt.Errorf("%s must list at most %d accounts", field, maxMediaAllowedAccounts)
	}
	seen := make(map[string]bool, len(list))
	for _, raw := range list {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || len(trimmed) > maxMediaAllowedAccountBytes || trimmed != raw || strings.ContainsAny(trimmed, " \t\r\n") {
			return fmt.Errorf("%s entries must be trimmed, non-empty account ids without whitespace", field)
		}
		if seen[trimmed] {
			return fmt.Errorf("%s: duplicate account %q", field, trimmed)
		}
		seen[trimmed] = true
	}
	return nil
}

func validateImageTokens(list []string, field string) error {
	if len(list) == 0 {
		return fmt.Errorf("%s must list at least one value", field)
	}
	seen := map[string]bool{}
	for _, t := range list {
		if !imageTokenRE.MatchString(t) {
			return fmt.Errorf("%s: %q must be a lowercase token", field, t)
		}
		if seen[t] {
			return fmt.Errorf("%s: %q is listed twice", field, t)
		}
		seen[t] = true
	}
	return nil
}
