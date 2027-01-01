package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/webhook"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"gopkg.in/yaml.v3"
)

const (
	// DefaultBaseHDMinConfirmations is the Base L2 confirmation floor for per-account HD deposits.
	DefaultBaseHDMinConfirmations = 2
	// DefaultBaseHDMinDepositCredits is $1.00 in micro-USD credits (1 USDC = 1,000,000 credits).
	DefaultBaseHDMinDepositCredits int64 = 1_000_000

	// DefaultTronUSDTContract is the canonical Tron mainnet TRC-20 USDT contract.
	DefaultTronUSDTContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	// DefaultTronMinConfirmations is the Tron solidification finality floor.
	DefaultTronMinConfirmations = 19
	// DefaultTronMinDepositCredits is $5.00 in micro-USD credits (1 USDT = 1,000,000 credits).
	DefaultTronMinDepositCredits int64 = 5_000_000
	// DefaultTronAPIKeyHeader is the default HTTP header for TronGrid/FullNode API keys.
	DefaultTronAPIKeyHeader = "TRON-PRO-API-KEY"

	// DefaultStripeAPIBaseURL is the canonical Stripe REST API base URL.
	DefaultStripeAPIBaseURL = "https://api.stripe.com"
	// DefaultStripeMinTopUpCredits is $9.00 in micro-USD credits (1 USD = 1,000,000 credits),
	// aligned with the $9 Starter Plan.
	DefaultStripeMinTopUpCredits int64 = 9_000_000
	// DefaultStripeMaxTopUpCredits is $500.00 in micro-USD credits.
	DefaultStripeMaxTopUpCredits int64 = 500_000_000
	// DefaultStripeAutoRechargeMaxMonthlyCapCredits is $10,000.00 in micro-USD credits.
	DefaultStripeAutoRechargeMaxMonthlyCapCredits int64 = 10_000_000_000
	// DefaultStripeTopUpLimit24hCredits is $500.00 of card top-ups per account in 24 hours.
	DefaultStripeTopUpLimit24hCredits int64 = 500_000_000
	// DefaultStripeTopUpLimit30dCredits is $2,000.00 of card top-ups per account in 30 days.
	DefaultStripeTopUpLimit30dCredits int64 = 2_000_000_000
	// DefaultStripeWebhookToleranceSeconds is the replay window for Stripe-Signature timestamps (5 minutes).
	DefaultStripeWebhookToleranceSeconds = 300
)

// TronRPCEndpoint configures one Tron FullNode HTTP API endpoint.
// In YAML, entries may be either a plain HTTPS URL string or a mapping with
// url, optional api_key (supports env:NAME), and optional api_key_header.
type TronRPCEndpoint struct {
	URL          string `yaml:"url"`
	APIKey       string `yaml:"api_key,omitempty"`
	APIKeyHeader string `yaml:"api_key_header,omitempty"`
}

// UnmarshalYAML supports both plain string URLs and structured endpoint objects.
func (e *TronRPCEndpoint) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		e.URL = strings.TrimSpace(raw)
		return nil
	}
	type plain TronRPCEndpoint
	var p plain
	if err := value.Decode(&p); err != nil {
		return err
	}
	e.URL = strings.TrimSpace(p.URL)
	e.APIKey = strings.TrimSpace(p.APIKey)
	e.APIKeyHeader = strings.TrimSpace(p.APIKeyHeader)
	return nil
}

// PrepaidTronConfig configures watch-only BIP-44 HD USDT (Tron TRC-20) prepaid
// deposits alongside Base USDC. Disabled cleanly when XPub is omitted.
type PrepaidTronConfig struct {
	XPub              string            `yaml:"xpub"`
	USDTContract      string            `yaml:"usdt_contract"`
	RPCURLs           []TronRPCEndpoint `yaml:"rpc_urls"`
	MinConfirmations  int               `yaml:"min_confirmations"`
	MinDepositCredits int64             `yaml:"min_deposit_credits"`
}

// EffectiveUSDTContract returns the configured TRC-20 USDT contract or the mainnet default.
func (t PrepaidTronConfig) EffectiveUSDTContract() string {
	if v := strings.TrimSpace(t.USDTContract); v != "" {
		return v
	}
	return DefaultTronUSDTContract
}

// EffectiveMinConfirmations returns the configured confirmation floor or the default (19).
func (t PrepaidTronConfig) EffectiveMinConfirmations() int {
	if t.MinConfirmations > 0 {
		return t.MinConfirmations
	}
	return DefaultTronMinConfirmations
}

// EffectiveMinDepositCredits returns the configured minimum deposit in micro-USD credits or $5.00.
func (t PrepaidTronConfig) EffectiveMinDepositCredits() int64 {
	if t.MinDepositCredits > 0 {
		return t.MinDepositCredits
	}
	return DefaultTronMinDepositCredits
}

// PrepaidBaseHDConfig configures watch-only BIP-44 HD Base USDC deposit
// addresses (m/44'/60'/0'/0/{index}). Disabled cleanly when XPub is omitted.
type PrepaidBaseHDConfig struct {
	XPub              string `yaml:"xpub"`
	MinConfirmations  int    `yaml:"min_confirmations"`
	MinDepositCredits int64  `yaml:"min_deposit_credits"`
}

// EffectiveMinConfirmations returns the configured Base HD confirmation floor or the default (2).
func (b PrepaidBaseHDConfig) EffectiveMinConfirmations() int {
	if b.MinConfirmations >= DefaultBaseHDMinConfirmations {
		return b.MinConfirmations
	}
	return DefaultBaseHDMinConfirmations
}

// EffectiveMinDepositCredits returns the configured minimum Base HD deposit in micro-USD credits or $1.00.
func (b PrepaidBaseHDConfig) EffectiveMinDepositCredits() int64 {
	if b.MinDepositCredits > 0 {
		return b.MinDepositCredits
	}
	return DefaultBaseHDMinDepositCredits
}

// PrepaidStripeConfig configures optional Stripe card top-ups and off-session
// auto-recharge (SPEC-052-R008). Disabled cleanly when SecretKey is omitted.
type PrepaidStripeConfig struct {
	SecretKey                        string `yaml:"secret_key"`
	WebhookSecret                    string `yaml:"webhook_secret"`
	APIBaseURL                       string `yaml:"api_base_url"`
	SuccessURL                       string `yaml:"success_url"`
	CancelURL                        string `yaml:"cancel_url"`
	MinTopUpCredits                  int64  `yaml:"min_topup_credits"`
	MaxTopUpCredits                  int64  `yaml:"max_topup_credits"`
	AutoRechargeMaxMonthlyCapCredits int64  `yaml:"auto_recharge_max_monthly_cap_credits"`
	WebhookToleranceSeconds          int    `yaml:"webhook_tolerance_seconds"`
	// TopUpLimit24hCredits and TopUpLimit30dCredits are rolling per-account
	// limits on card top-ups, checkout and auto-recharge together, in
	// micro-USD credits. Unset means $500 and $2,000; 0 turns a limit off.
	// A payment that already happened is credited whatever they say.
	TopUpLimit24hCredits *int64 `yaml:"topup_limit_24h_credits"`
	TopUpLimit30dCredits *int64 `yaml:"topup_limit_30d_credits"`
	// Unlimited Plan card subscription prices (SPEC-005 I.10). Each is a
	// Stripe Price id; checkout checks its amount and interval against the
	// plan price in code before use. Unset ids turn that card mode off.
	UnlimitedMonthlyPriceID  string `yaml:"unlimited_monthly_price_id"`
	UnlimitedAnnualPriceID   string `yaml:"unlimited_annual_price_id"`
	UnlimitedTrialFeePriceID string `yaml:"unlimited_trial_fee_price_id"`
	// UnlimitedPortalConfigurationID is the Stripe Billing Portal
	// configuration (bpc_...) used for Unlimited portal sessions. It should
	// allow payment-method updates, invoices and cancel at period end, with
	// subscription updates off; seat changes go through the API. Unset turns
	// the portal route off.
	UnlimitedPortalConfigurationID string `yaml:"unlimited_portal_configuration_id"`
	// UnlimitedTrialCardListID is the Stripe Radar value list (rsl_..., item
	// type card_fingerprint) that receives each card that had the $1 trial. A
	// Radar rule on that list refuses the card before a second trial charge.
	// Unset copies nothing; a reused card is then charged and refunded.
	UnlimitedTrialCardListID string `yaml:"unlimited_trial_card_list_id"`
	// SubscriptionBanCardListID is the Stripe Radar value list (rsl_..., item
	// type card_fingerprint) that receives the cards of accounts banned from
	// subscriptions. Its Radar rule must cover subscription payments only, not
	// top-ups. Unset lists nothing; such a payment is then charged and refunded.
	// Used only while prepaid.subscription_ban_matching_enabled is true.
	SubscriptionBanCardListID string `yaml:"subscription_ban_card_list_id"`
}

// Enabled reports whether Stripe card top-up is configured.
func (s PrepaidStripeConfig) Enabled() bool {
	return strings.TrimSpace(s.SecretKey) != ""
}

// LiveMode reports whether the configured Stripe secret key is a live-mode key.
func (s PrepaidStripeConfig) LiveMode() bool {
	k := strings.TrimSpace(s.SecretKey)
	return strings.HasPrefix(k, "sk_live_") || strings.HasPrefix(k, "rk_live_")
}

// EffectiveAPIBaseURL returns the configured Stripe API base URL or the default.
func (s PrepaidStripeConfig) EffectiveAPIBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(s.APIBaseURL), "/"); v != "" {
		return v
	}
	return DefaultStripeAPIBaseURL
}

// EffectiveMinTopUpCredits returns the configured minimum card top-up or $9.00.
func (s PrepaidStripeConfig) EffectiveMinTopUpCredits() int64 {
	if s.MinTopUpCredits > 0 {
		return s.MinTopUpCredits
	}
	return DefaultStripeMinTopUpCredits
}

// EffectiveMaxTopUpCredits returns the configured maximum card top-up or $500.00.
func (s PrepaidStripeConfig) EffectiveMaxTopUpCredits() int64 {
	if s.MaxTopUpCredits > 0 {
		return s.MaxTopUpCredits
	}
	return DefaultStripeMaxTopUpCredits
}

// EffectiveAutoRechargeMaxMonthlyCapCredits returns the maximum allowed monthly auto-recharge cap or $10,000.00.
func (s PrepaidStripeConfig) EffectiveAutoRechargeMaxMonthlyCapCredits() int64 {
	if s.AutoRechargeMaxMonthlyCapCredits > 0 {
		return s.AutoRechargeMaxMonthlyCapCredits
	}
	return DefaultStripeAutoRechargeMaxMonthlyCapCredits
}

// EffectiveTopUpLimit24hCredits returns the rolling 24-hour card top-up limit, 0 when off.
func (s PrepaidStripeConfig) EffectiveTopUpLimit24hCredits() int64 {
	if s.TopUpLimit24hCredits != nil {
		return *s.TopUpLimit24hCredits
	}
	return DefaultStripeTopUpLimit24hCredits
}

// EffectiveTopUpLimit30dCredits returns the rolling 30-day card top-up limit, 0 when off.
func (s PrepaidStripeConfig) EffectiveTopUpLimit30dCredits() int64 {
	if s.TopUpLimit30dCredits != nil {
		return *s.TopUpLimit30dCredits
	}
	return DefaultStripeTopUpLimit30dCredits
}

// EffectiveWebhookToleranceSeconds returns the configured webhook replay window or 300 seconds.
func (s PrepaidStripeConfig) EffectiveWebhookToleranceSeconds() int {
	if s.WebhookToleranceSeconds > 0 {
		return s.WebhookToleranceSeconds
	}
	return DefaultStripeWebhookToleranceSeconds
}

// PrepaidConfig is the SPEC-052 wallet top-up. PayTo is the Base address that
// receives buyers' USDC; without it no Base payment is taken. Tron configures
// optional watch-only TRC-20 USDT deposits. Stripe configures optional card
// top-ups and auto-recharge. Values apply at coordinator start.
type PrepaidConfig struct {
	PayTo          string                   `yaml:"pay_to"`
	FacilitatorURL string                   `yaml:"facilitator_url"`
	RPCURLs        []string                 `yaml:"rpc_urls"`
	BaseHD         PrepaidBaseHDConfig      `yaml:"base_hd"`
	Tron           PrepaidTronConfig        `yaml:"tron"`
	Stripe         PrepaidStripeConfig      `yaml:"stripe"`
	Conversions    PrepaidConversionsConfig `yaml:"conversions"`
	// SubscriptionBanMatchingEnabled lets a subscription ban also cover other
	// accounts that share a card or a sign-in with the banned one (SPEC-005
	// §2.1k items 8 to 12). Off by default: a ban then covers its own account
	// only, and nothing is kept for matching. Applied at boot and on SIGHUP. The
	// gateway has a setting of the same name under features; turn this one on
	// first and off last.
	SubscriptionBanMatchingEnabled bool `yaml:"subscription_ban_matching_enabled"`
}

// PrepaidConversionsConfig configures optional server-side ad conversion
// delivery (Meta CAPI, Reddit CAPI, Google Data Manager API v1).
// Every provider is disabled unless its required credentials are configured.
type PrepaidConversionsConfig struct {
	PollIntervalSeconds int `yaml:"poll_interval_seconds"`
	HTTPTimeoutSeconds  int `yaml:"http_timeout_seconds"`
	LeaseTTLSeconds     int `yaml:"lease_ttl_seconds"`
	BatchSize           int `yaml:"batch_size"`
	MaxAttempts         int `yaml:"max_attempts"`

	MetaAPIBaseURL    string `yaml:"meta_api_base_url"`
	MetaPixelID       string `yaml:"meta_pixel_id"`
	MetaAccessToken   string `yaml:"meta_access_token"`
	MetaTestEventCode string `yaml:"meta_test_event_code"`

	RedditAPIBaseURL  string `yaml:"reddit_api_base_url"`
	RedditPixelID     string `yaml:"reddit_pixel_id"`
	RedditAccessToken string `yaml:"reddit_access_token"`
	RedditTestMode    bool   `yaml:"reddit_test_mode"`

	GoogleAPIBaseURL             string `yaml:"google_api_base_url"`
	GoogleTokenURL               string `yaml:"google_token_url"`
	GoogleCustomerID             string `yaml:"google_customer_id"`
	GoogleLoginCustomerID        string `yaml:"google_login_customer_id"`
	GoogleQuotaProject           string `yaml:"google_quota_project"`
	GoogleDeveloperToken         string `yaml:"google_developer_token"` // deprecated: unused by Google Data Manager API v1
	GoogleValidateOnly           bool   `yaml:"google_validate_only"`
	GoogleAccessToken            string `yaml:"google_access_token"`
	GoogleRefreshToken           string `yaml:"google_refresh_token"`
	GoogleClientID               string `yaml:"google_client_id"`
	GoogleClientSecret           string `yaml:"google_client_secret"`
	GoogleTrialActionID          string `yaml:"google_trial_action_id"`
	GooglePaidActionID           string `yaml:"google_paid_action_id"`
	GooglePaidAfterTrialActionID string `yaml:"google_paid_after_trial_action_id"`
}

var evmAddressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

func validateDistinctHTTPSRPCURLs(rpcs []string, fieldName string) error {
	hosts := map[string]bool{}
	for _, raw := range rpcs {
		if u, err := url.Parse(raw); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("%s must contain https URLs", fieldName)
		} else {
			hosts[strings.ToLower(u.Hostname())] = true
		}
	}
	if len(hosts) < 2 || len(hosts) != len(rpcs) {
		return fmt.Errorf("%s needs at least two endpoints, each on its own host", fieldName)
	}
	return nil
}

func (c Config) validatePrepaid() error {
	p := c.Prepaid
	if p.PayTo != "" {
		if !evmAddressPattern.MatchString(p.PayTo) {
			return fmt.Errorf("prepaid.pay_to must be a 0x address")
		}
		if u, err := url.Parse(p.FacilitatorURL); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("prepaid.facilitator_url and prepaid.rpc_urls must be https URLs")
		}
		// One endpoint alone could invent a payment.
		if err := validateDistinctHTTPSRPCURLs(p.RPCURLs, "prepaid.rpc_urls"); err != nil {
			return err
		}
	}
	if err := c.validatePrepaidBaseHD(); err != nil {
		return err
	}
	if err := c.validatePrepaidTron(); err != nil {
		return err
	}
	if err := c.validatePrepaidStripe(); err != nil {
		return err
	}
	return c.validatePrepaidConversions()
}

var (
	conversionIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	googleDigitsIDPattern = regexp.MustCompile(`^[0-9]{1,32}$`)
)

func validateGoogleCustomerID(fieldName, raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil
	}
	digits := strings.ReplaceAll(v, "-", "")
	if !googleDigitsIDPattern.MatchString(digits) {
		return fmt.Errorf("%s must contain only digits and optional hyphens", fieldName)
	}
	return nil
}

func validateGoogleActionID(fieldName, raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil
	}
	if !googleDigitsIDPattern.MatchString(v) {
		return fmt.Errorf("%s must be numeric", fieldName)
	}
	return nil
}

func validateConversionEndpointURL(fieldName, raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("%s must be an https URL without credentials, query, or fragment", fieldName)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("%s host must not be loopback", fieldName)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !webhook.PublicAddr(addr) {
			return fmt.Errorf("%s host IP must be globally routable", fieldName)
		}
	}
	return nil
}

func validateConversionID(fieldName, raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil
	}
	if v == "." || v == ".." || !conversionIDPattern.MatchString(v) {
		return fmt.Errorf("%s has invalid characters", fieldName)
	}
	return nil
}

func (c Config) validatePrepaidConversions() error {
	cv := c.Prepaid.Conversions
	if cv.PollIntervalSeconds != 0 && (cv.PollIntervalSeconds < 5 || cv.PollIntervalSeconds > 3600) {
		return fmt.Errorf("prepaid.conversions.poll_interval_seconds must be between 5 and 3600")
	}
	if cv.HTTPTimeoutSeconds != 0 && (cv.HTTPTimeoutSeconds < 1 || cv.HTTPTimeoutSeconds > 30) {
		return fmt.Errorf("prepaid.conversions.http_timeout_seconds must be between 1 and 30")
	}
	if cv.LeaseTTLSeconds != 0 && (cv.LeaseTTLSeconds < 30 || cv.LeaseTTLSeconds > 3600) {
		return fmt.Errorf("prepaid.conversions.lease_ttl_seconds must be between 30 and 3600")
	}
	if cv.BatchSize != 0 && (cv.BatchSize < 1 || cv.BatchSize > 50) {
		return fmt.Errorf("prepaid.conversions.batch_size must be between 1 and 50")
	}
	if cv.MaxAttempts != 0 && (cv.MaxAttempts < 1 || cv.MaxAttempts > 20) {
		return fmt.Errorf("prepaid.conversions.max_attempts must be between 1 and 20")
	}
	for _, pair := range []struct{ name, val string }{
		{"prepaid.conversions.meta_api_base_url", cv.MetaAPIBaseURL},
		{"prepaid.conversions.reddit_api_base_url", cv.RedditAPIBaseURL},
		{"prepaid.conversions.google_api_base_url", cv.GoogleAPIBaseURL},
		{"prepaid.conversions.google_token_url", cv.GoogleTokenURL},
	} {
		if err := validateConversionEndpointURL(pair.name, pair.val); err != nil {
			return err
		}
	}
	if raw := strings.TrimSpace(cv.GoogleAPIBaseURL); raw != "" {
		if u, err := url.Parse(raw); err == nil {
			host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
			if host == "googleads.googleapis.com" || strings.HasSuffix(host, ".googleads.googleapis.com") {
				return fmt.Errorf("prepaid.conversions.google_api_base_url: legacy googleads.googleapis.com is unsupported; omit or use https://datamanager.googleapis.com/v1")
			}
		}
	}
	for _, pair := range []struct{ name, val string }{
		{"prepaid.conversions.meta_pixel_id", cv.MetaPixelID},
		{"prepaid.conversions.reddit_pixel_id", cv.RedditPixelID},
		{"prepaid.conversions.google_quota_project", cv.GoogleQuotaProject},
	} {
		if err := validateConversionID(pair.name, pair.val); err != nil {
			return err
		}
	}
	for _, pair := range []struct{ name, val string }{
		{"prepaid.conversions.google_customer_id", cv.GoogleCustomerID},
		{"prepaid.conversions.google_login_customer_id", cv.GoogleLoginCustomerID},
	} {
		if err := validateGoogleCustomerID(pair.name, pair.val); err != nil {
			return err
		}
	}
	for _, pair := range []struct{ name, val string }{
		{"prepaid.conversions.google_trial_action_id", cv.GoogleTrialActionID},
		{"prepaid.conversions.google_paid_action_id", cv.GooglePaidActionID},
		{"prepaid.conversions.google_paid_after_trial_action_id", cv.GooglePaidAfterTrialActionID},
	} {
		if err := validateGoogleActionID(pair.name, pair.val); err != nil {
			return err
		}
	}
	hasMeta := strings.TrimSpace(cv.MetaPixelID) != "" || strings.TrimSpace(cv.MetaAccessToken) != ""
	if hasMeta && (strings.TrimSpace(cv.MetaPixelID) == "" || strings.TrimSpace(cv.MetaAccessToken) == "") {
		return fmt.Errorf("prepaid.conversions: meta_pixel_id and meta_access_token must both be set")
	}
	hasReddit := strings.TrimSpace(cv.RedditPixelID) != "" || strings.TrimSpace(cv.RedditAccessToken) != ""
	if hasReddit && (strings.TrimSpace(cv.RedditPixelID) == "" || strings.TrimSpace(cv.RedditAccessToken) == "") {
		return fmt.Errorf("prepaid.conversions: reddit_pixel_id and reddit_access_token must both be set")
	}
	hasGoogleAny := strings.TrimSpace(cv.GoogleCustomerID) != "" ||
		strings.TrimSpace(cv.GoogleLoginCustomerID) != "" ||
		strings.TrimSpace(cv.GoogleQuotaProject) != "" ||
		cv.GoogleValidateOnly ||
		strings.TrimSpace(cv.GoogleAccessToken) != "" ||
		strings.TrimSpace(cv.GoogleRefreshToken) != "" ||
		strings.TrimSpace(cv.GoogleClientID) != "" ||
		strings.TrimSpace(cv.GoogleClientSecret) != "" ||
		strings.TrimSpace(cv.GoogleTrialActionID) != "" ||
		strings.TrimSpace(cv.GooglePaidActionID) != "" ||
		strings.TrimSpace(cv.GooglePaidAfterTrialActionID) != ""
	if hasGoogleAny {
		if strings.TrimSpace(cv.GoogleCustomerID) == "" {
			return fmt.Errorf("prepaid.conversions: google_customer_id is required when Google conversions are configured")
		}
		hasStatic := strings.TrimSpace(cv.GoogleAccessToken) != ""
		hasOAuth := strings.TrimSpace(cv.GoogleRefreshToken) != "" &&
			strings.TrimSpace(cv.GoogleClientID) != "" &&
			strings.TrimSpace(cv.GoogleClientSecret) != ""
		if !hasStatic && !hasOAuth {
			return fmt.Errorf("prepaid.conversions: Google conversions require google_access_token or all of google_refresh_token, google_client_id, google_client_secret")
		}
		if strings.TrimSpace(cv.GoogleTrialActionID) == "" &&
			strings.TrimSpace(cv.GooglePaidActionID) == "" &&
			strings.TrimSpace(cv.GooglePaidAfterTrialActionID) == "" {
			return fmt.Errorf("prepaid.conversions: at least one of google_trial_action_id, google_paid_action_id, or google_paid_after_trial_action_id is required when Google conversions are configured")
		}
	}
	return nil
}

func sameXPubKeyMaterial(a, b string) bool {
	if a == b {
		return true
	}
	rawA, errA := decodeBase58Check(strings.TrimSpace(a))
	rawB, errB := decodeBase58Check(strings.TrimSpace(b))
	if errA != nil || errB != nil || len(rawA) != 78 || len(rawB) != 78 {
		return false
	}
	// Compare chainCode (raw[13:45]) and compressed secp256k1 pubKey (raw[45:78]).
	return bytes.Equal(rawA[13:78], rawB[13:78])
}

func (c Config) validatePrepaidBaseHD() error {
	b := c.Prepaid.BaseHD
	xpub := strings.TrimSpace(b.XPub)
	if xpub == "" {
		return nil
	}
	if err := validateWatchOnlyXPub(xpub); err != nil {
		return fmt.Errorf("prepaid.base_hd.xpub: %w", err)
	}
	if tronXPub := strings.TrimSpace(c.Prepaid.Tron.XPub); tronXPub != "" && sameXPubKeyMaterial(xpub, tronXPub) {
		return fmt.Errorf("prepaid.base_hd.xpub must be distinct from prepaid.tron.xpub")
	}
	if b.MinConfirmations < 0 || b.MinConfirmations == 1 {
		return fmt.Errorf("prepaid.base_hd.min_confirmations must be 0 (default 2) or >= 2")
	}
	if b.MinDepositCredits < 0 {
		return fmt.Errorf("prepaid.base_hd.min_deposit_credits must be >= 0")
	}
	if err := validateDistinctHTTPSRPCURLs(c.Prepaid.RPCURLs, "prepaid.rpc_urls"); err != nil {
		return err
	}
	return nil
}

func (c Config) validatePrepaidStripe() error {
	s := c.Prepaid.Stripe
	sk := strings.TrimSpace(s.SecretKey)
	ws := strings.TrimSpace(s.WebhookSecret)
	if sk == "" {
		if ws != "" {
			return fmt.Errorf("prepaid.stripe.webhook_secret is set without prepaid.stripe.secret_key")
		}
		return nil
	}
	isLive := strings.HasPrefix(sk, "sk_live_") || strings.HasPrefix(sk, "rk_live_")
	isTest := strings.HasPrefix(sk, "sk_test_") || strings.HasPrefix(sk, "rk_test_")
	if !isLive && !isTest {
		return fmt.Errorf("prepaid.stripe.secret_key must start with sk_live_, sk_test_, rk_live_, or rk_test_")
	}
	if !strings.HasPrefix(ws, "whsec_") || len(ws) <= len("whsec_") {
		return fmt.Errorf("prepaid.stripe.webhook_secret must be a non-empty whsec_ signing secret")
	}
	if apiBase := strings.TrimSpace(s.APIBaseURL); apiBase != "" {
		u, err := url.Parse(apiBase)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return fmt.Errorf("prepaid.stripe.api_base_url must be an https URL without credentials")
		}
	}
	for _, pair := range []struct {
		name string
		raw  string
	}{
		{"prepaid.stripe.success_url", s.SuccessURL},
		{"prepaid.stripe.cancel_url", s.CancelURL},
	} {
		if v := strings.TrimSpace(pair.raw); v != "" {
			u, err := url.Parse(v)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
				return fmt.Errorf("%s must be an https URL without credentials", pair.name)
			}
		}
	}
	if s.MinTopUpCredits < 0 {
		return fmt.Errorf("prepaid.stripe.min_topup_credits must be >= 0")
	}
	if s.MaxTopUpCredits < 0 {
		return fmt.Errorf("prepaid.stripe.max_topup_credits must be >= 0")
	}
	if s.AutoRechargeMaxMonthlyCapCredits < 0 {
		return fmt.Errorf("prepaid.stripe.auto_recharge_max_monthly_cap_credits must be >= 0")
	}
	minTopUp := s.EffectiveMinTopUpCredits()
	for _, l := range []struct {
		key   string
		value int64
	}{
		{"topup_limit_24h_credits", s.EffectiveTopUpLimit24hCredits()},
		{"topup_limit_30d_credits", s.EffectiveTopUpLimit30dCredits()},
	} {
		if l.value < 0 || (l.value > 0 && l.value < minTopUp) {
			return fmt.Errorf("prepaid.stripe.%s must be 0 (off) or >= min_topup_credits", l.key)
		}
	}
	maxTopUp := s.EffectiveMaxTopUpCredits()
	maxCap := s.EffectiveAutoRechargeMaxMonthlyCapCredits()
	if minTopUp < 1_000_000 || minTopUp%10_000 != 0 {
		return fmt.Errorf("prepaid.stripe.min_topup_credits must be at least $1.00 and a whole number of cents")
	}
	if maxTopUp%10_000 != 0 || maxTopUp < minTopUp {
		return fmt.Errorf("prepaid.stripe.max_topup_credits must be a whole number of cents >= min_topup_credits")
	}
	if maxCap%10_000 != 0 || maxCap < maxTopUp {
		return fmt.Errorf("prepaid.stripe.auto_recharge_max_monthly_cap_credits must be a whole number of cents >= max_topup_credits")
	}
	if s.WebhookToleranceSeconds < 0 || s.WebhookToleranceSeconds > 3600 {
		return fmt.Errorf("prepaid.stripe.webhook_tolerance_seconds must be between 0 and 3600")
	}
	for _, pair := range []struct {
		name string
		raw  string
	}{
		{"prepaid.stripe.unlimited_monthly_price_id", s.UnlimitedMonthlyPriceID},
		{"prepaid.stripe.unlimited_annual_price_id", s.UnlimitedAnnualPriceID},
		{"prepaid.stripe.unlimited_trial_fee_price_id", s.UnlimitedTrialFeePriceID},
	} {
		if v := strings.TrimSpace(pair.raw); v != "" && !stripePriceIDPattern.MatchString(v) {
			return fmt.Errorf("%s must be a Stripe price id (price_...)", pair.name)
		}
	}
	if v := strings.TrimSpace(s.UnlimitedPortalConfigurationID); v != "" && !stripePortalConfigIDPattern.MatchString(v) {
		return fmt.Errorf("prepaid.stripe.unlimited_portal_configuration_id must be a Stripe portal configuration id (bpc_...)")
	}
	if v := strings.TrimSpace(s.UnlimitedTrialCardListID); v != "" && !stripeValueListIDPattern.MatchString(v) {
		return fmt.Errorf("prepaid.stripe.unlimited_trial_card_list_id must be a Stripe Radar value list id (rsl_...)")
	}
	if v := strings.TrimSpace(s.SubscriptionBanCardListID); v != "" {
		if !stripeValueListIDPattern.MatchString(v) {
			return fmt.Errorf("prepaid.stripe.subscription_ban_card_list_id must be a Stripe Radar value list id (rsl_...)")
		}
		if v == strings.TrimSpace(s.UnlimitedTrialCardListID) {
			return fmt.Errorf("prepaid.stripe.subscription_ban_card_list_id and unlimited_trial_card_list_id must differ")
		}
	}
	return nil
}

var (
	stripePriceIDPattern               = regexp.MustCompile(`^price_[A-Za-z0-9]{1,200}$`)
	stripePortalConfigIDPattern        = regexp.MustCompile(`^bpc_[A-Za-z0-9]{1,200}$`)
	stripeValueListIDPattern           = regexp.MustCompile(`^rsl_[A-Za-z0-9]{1,200}$`)
	stripePaymentMethodConfigIDPattern = regexp.MustCompile(`^pmc_[A-Za-z0-9]{1,96}$`)
)

func (c Config) validatePrepaidTron() error {
	t := c.Prepaid.Tron
	xpub := strings.TrimSpace(t.XPub)
	if xpub == "" {
		return nil
	}
	if err := validateWatchOnlyXPub(xpub); err != nil {
		return fmt.Errorf("prepaid.tron.xpub: %w", err)
	}
	contract := t.EffectiveUSDTContract()
	if err := validateTronBase58Address(contract); err != nil {
		return fmt.Errorf("prepaid.tron.usdt_contract: %w", err)
	}
	if t.MinConfirmations < 0 {
		return fmt.Errorf("prepaid.tron.min_confirmations must be >= 0")
	}
	if t.MinDepositCredits < 0 {
		return fmt.Errorf("prepaid.tron.min_deposit_credits must be >= 0")
	}
	hosts := map[string]bool{}
	for i, ep := range t.RPCURLs {
		u, err := url.Parse(strings.TrimSpace(ep.URL))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("prepaid.tron.rpc_urls[%d] must be an https URL", i)
		}
		if strings.TrimSpace(ep.APIKeyHeader) != "" && strings.ContainsAny(ep.APIKeyHeader, "\r\n:") {
			return fmt.Errorf("prepaid.tron.rpc_urls[%d].api_key_header is invalid", i)
		}
		hosts[strings.ToLower(u.Hostname())] = true
	}
	if len(hosts) < 2 || len(hosts) != len(t.RPCURLs) {
		return fmt.Errorf("prepaid.tron.rpc_urls needs at least two endpoints, each on its own host")
	}
	return nil
}

const (
	bip32XPubVersion uint32 = 0x0488B21E // xpub
	bip32XPrvVersion uint32 = 0x0488ADE4 // xprv
	bip32YPrvVersion uint32 = 0x049D7878 // yprv
	bip32ZPrvVersion uint32 = 0x04B2430C // zprv
	bip32TPrvVersion uint32 = 0x04358394 // tprv
)

func validateWatchOnlyXPub(xpub string) error {
	lower := strings.ToLower(xpub)
	if strings.HasPrefix(lower, "xprv") || strings.HasPrefix(lower, "yprv") ||
		strings.HasPrefix(lower, "zprv") || strings.HasPrefix(lower, "tprv") {
		return fmt.Errorf("private extended keys (xprv) are forbidden; provide a watch-only xpub")
	}
	raw, err := decodeBase58Check(xpub)
	if err != nil {
		return fmt.Errorf("invalid Base58Check encoding: %w", err)
	}
	if len(raw) != 78 {
		return fmt.Errorf("expected 78-byte BIP-32 extended key payload, got %d", len(raw))
	}
	ver := binary.BigEndian.Uint32(raw[0:4])
	switch ver {
	case bip32XPrvVersion, bip32YPrvVersion, bip32ZPrvVersion, bip32TPrvVersion:
		return fmt.Errorf("private extended keys (xprv) are forbidden; provide a watch-only xpub")
	case bip32XPubVersion:
	default:
		return fmt.Errorf("unsupported BIP-32 extended key version 0x%08x (expected xpub)", ver)
	}
	pubBytes := raw[45:78]
	if pubBytes[0] != 0x02 && pubBytes[0] != 0x03 {
		return fmt.Errorf("extended key does not contain a compressed secp256k1 public key")
	}
	if _, err := secp256k1.ParsePubKey(pubBytes); err != nil {
		return fmt.Errorf("invalid secp256k1 public key in xpub: %w", err)
	}
	return nil
}

func validateTronBase58Address(addr string) error {
	if !strings.HasPrefix(addr, "T") {
		return fmt.Errorf("must be a Base58Check Tron address starting with T")
	}
	raw, err := decodeBase58Check(addr)
	if err != nil {
		return fmt.Errorf("invalid Tron Base58Check address: %w", err)
	}
	if len(raw) != 21 || raw[0] != 0x41 {
		return fmt.Errorf("must decode to a 21-byte Tron mainnet address (0x41 prefix)")
	}
	return nil
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func decodeBase58Check(s string) ([]byte, error) {
	if s == "" {
		return nil, fmt.Errorf("empty string")
	}
	n := new(big.Int)
	radix := big.NewInt(58)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(base58Alphabet, s[i])
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", s[i])
		}
		n.Mul(n, radix)
		n.Add(n, big.NewInt(int64(idx)))
	}
	leadingZeros := 0
	for leadingZeros < len(s) && s[leadingZeros] == '1' {
		leadingZeros++
	}
	decoded := n.Bytes()
	out := make([]byte, leadingZeros+len(decoded))
	copy(out[leadingZeros:], decoded)
	if len(out) < 5 {
		return nil, fmt.Errorf("decoded payload too short")
	}
	payload := out[:len(out)-4]
	checksum := out[len(out)-4:]
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	if !bytes.Equal(checksum, h2[:4]) {
		return nil, fmt.Errorf("checksum mismatch")
	}
	return payload, nil
}
