package conversions

import (
	"strings"
	"time"
)

const (
	ProviderMeta   = "meta"
	ProviderReddit = "reddit"
	ProviderGoogle = "google"

	EventTrialStarted = "unlimited_trial_started"
	EventPaid         = "unlimited_paid"

	DefaultMetaAPIBaseURL   = "https://graph.facebook.com/v21.0"
	DefaultRedditAPIBaseURL = "https://ads-api.reddit.com/api/v2.0"
	DefaultGoogleAPIBaseURL = "https://datamanager.googleapis.com/v1"
	DefaultGoogleTokenURL   = "https://oauth2.googleapis.com/token"

	DefaultPollInterval = 30 * time.Second
	DefaultHTTPTimeout  = 10 * time.Second
	DefaultLeaseTTL     = 5 * time.Minute
	DefaultBatchSize    = 10
	DefaultMaxAttempts  = 8
)

// Config holds optional server-side ad conversion settings. Every provider is
// disabled unless its required credentials are populated.
type Config struct {
	PollInterval time.Duration
	HTTPTimeout  time.Duration
	LeaseTTL     time.Duration
	BatchSize    int
	MaxAttempts  int

	MetaAPIBaseURL    string
	MetaPixelID       string
	MetaAccessToken   string
	MetaTestEventCode string

	RedditAPIBaseURL  string
	RedditPixelID     string
	RedditAccessToken string
	RedditTestMode    bool

	GoogleAPIBaseURL             string
	GoogleTokenURL               string
	GoogleCustomerID             string
	GoogleLoginCustomerID        string
	GoogleQuotaProject           string
	GoogleDeveloperToken         string // deprecated: unused by Google Data Manager API v1
	GoogleValidateOnly           bool
	GoogleAccessToken            string
	GoogleRefreshToken           string
	GoogleClientID               string
	GoogleClientSecret           string
	GoogleTrialActionID          string
	GooglePaidActionID           string
	GooglePaidAfterTrialActionID string
}

func (c Config) MetaEnabled() bool {
	return strings.TrimSpace(c.MetaPixelID) != "" && strings.TrimSpace(c.MetaAccessToken) != ""
}

func (c Config) RedditEnabled() bool {
	return strings.TrimSpace(c.RedditPixelID) != "" && strings.TrimSpace(c.RedditAccessToken) != ""
}

func (c Config) GoogleEnabled() bool {
	if strings.TrimSpace(c.GoogleCustomerID) == "" {
		return false
	}
	hasStatic := strings.TrimSpace(c.GoogleAccessToken) != ""
	hasOAuth := strings.TrimSpace(c.GoogleRefreshToken) != "" &&
		strings.TrimSpace(c.GoogleClientID) != "" &&
		strings.TrimSpace(c.GoogleClientSecret) != ""
	if !hasStatic && !hasOAuth {
		return false
	}
	return strings.TrimSpace(c.GoogleTrialActionID) != "" ||
		strings.TrimSpace(c.GooglePaidActionID) != "" ||
		strings.TrimSpace(c.GooglePaidAfterTrialActionID) != ""
}

func (c Config) EnabledProviders() []string {
	var out []string
	if c.MetaEnabled() {
		out = append(out, ProviderMeta)
	}
	if c.RedditEnabled() {
		out = append(out, ProviderReddit)
	}
	if c.GoogleEnabled() {
		out = append(out, ProviderGoogle)
	}
	return out
}

func (c Config) AnyEnabled() bool {
	return c.MetaEnabled() || c.RedditEnabled() || c.GoogleEnabled()
}

func (c Config) GoogleActionIDForEvent(eventName string) string {
	if eventName == EventTrialStarted {
		return strings.TrimSpace(c.GoogleTrialActionID)
	}
	return strings.TrimSpace(c.GooglePaidActionID)
}

func (c Config) metaBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(c.MetaAPIBaseURL), "/"); v != "" {
		return v
	}
	return DefaultMetaAPIBaseURL
}

func (c Config) redditBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(c.RedditAPIBaseURL), "/"); v != "" {
		return v
	}
	return DefaultRedditAPIBaseURL
}

func (c Config) googleBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(c.GoogleAPIBaseURL), "/"); v != "" {
		return v
	}
	return DefaultGoogleAPIBaseURL
}

func (c Config) googleTokenURL() string {
	if v := strings.TrimSpace(c.GoogleTokenURL); v != "" {
		return v
	}
	return DefaultGoogleTokenURL
}

func (c Config) pollInterval() time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return DefaultPollInterval
}

func (c Config) httpTimeout() time.Duration {
	if c.HTTPTimeout > 0 {
		return c.HTTPTimeout
	}
	return DefaultHTTPTimeout
}

func (c Config) batchSize() int {
	if c.BatchSize > 0 {
		return c.BatchSize
	}
	return DefaultBatchSize
}

// leaseTTL guarantees the lease covers worst-case sequential batch runtime
// (3*HTTPTimeout for 401 + OAuth refresh + retry, plus DB write margin per row)
// so concurrent deployments never double-claim live rows mid-batch.
func (c Config) leaseTTL() time.Duration {
	minTTL := time.Duration(c.batchSize()) * (3*c.httpTimeout() + 5*time.Second)
	if minTTL < DefaultLeaseTTL {
		minTTL = DefaultLeaseTTL
	}
	if c.LeaseTTL >= minTTL {
		return c.LeaseTTL
	}
	return minTTL
}

func (c Config) maxAttempts() int {
	if c.MaxAttempts > 0 {
		return c.MaxAttempts
	}
	return DefaultMaxAttempts
}
