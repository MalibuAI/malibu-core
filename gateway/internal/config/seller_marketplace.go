package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

// SellerMarketplaceConfig turns on the SPEC-056 seller marketplace: the
// /v1/seller/* API and seller routing. Off by default. The vault KEKs come
// from MALIBU_SELLER_VAULT_KEK and MALIBU_SELLER_VAULT_FINGERPRINT_KEK, and
// the ledger client uses coordinator.buyer_url and coordinator.payout_token
// (coordinator.service_token when that is unset).
type SellerMarketplaceConfig struct {
	Enabled bool `yaml:"enabled"`
	// DBPath is the seller marketplace SQLite file. Every gateway instance
	// (blue/green colours) MUST use the same file: SIWE challenges and bind
	// tickets issued on one instance are spent on another.
	DBPath string `yaml:"db_path"`
	// ProxyURL (http, https or socks5; may be env:NAME) and LocalEgressIP
	// route seller-key traffic out apart from Malibu's own egress.
	ProxyURL      string `yaml:"proxy_url"`
	LocalEgressIP string `yaml:"local_egress_ip"`
	// ReloadIntervalSeconds is the order book reload period (0 = default).
	ReloadIntervalSeconds int `yaml:"reload_interval_seconds"`
	// AllowSharedEgress lets seller traffic use the host's own egress when
	// neither proxy_url nor local_egress_ip is set (dev and staging only).
	AllowSharedEgress bool `yaml:"allow_shared_egress"`
	// SelfServe opens listing to every seller (SPEC-056-R006 item 7). It
	// intentionally defaults to false (fail-closed until explicitly enabled);
	// no committed non-prod config enables seller_marketplace, prod compose pins
	// self_serve: false, and openSellerMarket logs the partner-only mode at
	// startup. While false, only sellers on the ledger's partner track
	// (SPEC-056-R007) may discover, list, re-check or resume offers, and
	// routing skips every other seller's offers. When true, startup checks the
	// ledger holds and the open ceilings (R006 item 7) and forces it off if
	// any is missing or not positive.
	SelfServe bool `yaml:"self_serve"`
	// PartnerAccounts is a comma-separated list of partner seller account IDs
	// (operator-set; may be env:NAME, so IDs stay out of committed config;
	// case-insensitive "none" is treated as empty). Deprecated once ledger
	// tracks are active: the Gateway only compares it with the ledger's
	// partner track and logs the difference; it never routes by it.
	PartnerAccounts string `yaml:"partner_accounts"`
	// OpenDailyCeilingUSD caps what one credential group earns for buyers per
	// UTC day at the ceiling of its seller's open-track level (SPEC-056-R007).
	// Unset levels take the launch defaults; 0 means no level ceiling.
	OpenDailyCeilingUSD SellerCeilingUSD `yaml:"open_daily_ceiling_usd"`
	// MaxDiscountPercent is the deepest discount a seller may set on a new
	// price, 5..80 (SPEC-056-R004 v0.4.11); 0 means 50. Raise it above 50 only
	// once every colour and every rollback target runs v0.4.11 or later: an
	// older release pays a share under 50% at its 90% buyback share.
	MaxDiscountPercent int `yaml:"max_discount_percent"`
}

// SellerCeilingUSD is one daily ceiling per open-track trust level, in USD.
type SellerCeilingUSD struct {
	New         *float64 `yaml:"new"`
	Established *float64 `yaml:"established"`
	Trusted     *float64 `yaml:"trusted"`
}

// Launch default open-track daily ceilings, in USD (SPEC-056-R007).
const (
	DefaultSellerCeilingUSDNew         = 25
	DefaultSellerCeilingUSDEstablished = 150
	DefaultSellerCeilingUSDTrusted     = 0
	maxSellerCeilingUSD                = 1_000_000
)

// For returns the ceiling of level in USD (0 = none); an unknown level reads
// as new, the strictest.
func (c SellerCeilingUSD) For(level string) float64 {
	pick := func(v *float64, def float64) float64 {
		if v == nil {
			return def
		}
		return *v
	}
	switch level {
	case "established":
		return pick(c.Established, DefaultSellerCeilingUSDEstablished)
	case "trusted":
		return pick(c.Trusted, DefaultSellerCeilingUSDTrusted)
	default:
		return pick(c.New, DefaultSellerCeilingUSDNew)
	}
}

// PartnerAccountSet parses PartnerAccounts (after env resolution) into a set.
// Blank entries and the case-insensitive sentinel "none" are ignored.
func (c SellerMarketplaceConfig) PartnerAccountSet() map[string]struct{} {
	out := map[string]struct{}{}
	for _, id := range strings.Split(c.PartnerAccounts, ",") {
		if id = strings.TrimSpace(id); id != "" && !strings.EqualFold(id, "none") {
			out[id] = struct{}{}
		}
	}
	return out
}

func (c *SellerMarketplaceConfig) resolveEnv() error {
	if !c.Enabled {
		return nil
	}
	v, err := resolveEnvValue("seller_marketplace.proxy_url", c.ProxyURL)
	if err != nil {
		return err
	}
	c.ProxyURL = v
	// An unset partner list variable means no partners (fail closed), not a
	// failed start: the Gateway logs the partner count at startup.
	if name, ok := strings.CutPrefix(c.PartnerAccounts, "env:"); ok {
		c.PartnerAccounts = os.Getenv(name)
	}
	return nil
}

func (c SellerMarketplaceConfig) validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.DBPath) == "" {
		return fmt.Errorf("seller_marketplace.db_path is required when seller_marketplace.enabled")
	}
	if p := strings.TrimSpace(c.ProxyURL); p != "" {
		u, err := url.Parse(p)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5") {
			return fmt.Errorf("seller_marketplace.proxy_url must be an http, https or socks5 URL with a host")
		}
		if u.User != nil && u.Scheme == "http" {
			return fmt.Errorf("seller_marketplace.proxy_url with credentials must use https or socks5")
		}
	}
	if ip := strings.TrimSpace(c.LocalEgressIP); ip != "" && net.ParseIP(ip) == nil {
		return fmt.Errorf("seller_marketplace.local_egress_ip must be an IP address")
	}
	if strings.TrimSpace(c.ProxyURL) == "" && strings.TrimSpace(c.LocalEgressIP) == "" && !c.AllowSharedEgress {
		return fmt.Errorf("seller_marketplace needs proxy_url or local_egress_ip (isolated seller egress), or allow_shared_egress: true")
	}
	for _, id := range strings.Split(c.PartnerAccounts, ",") {
		if id = strings.TrimSpace(id); strings.ContainsAny(id, " \t\r\n") {
			return fmt.Errorf("seller_marketplace.partner_accounts must be comma-separated account IDs")
		}
	}
	for _, lvl := range []string{"new", "established", "trusted"} {
		if v := c.OpenDailyCeilingUSD.For(lvl); !(v == 0 || (v >= 1 && v <= maxSellerCeilingUSD)) {
			return fmt.Errorf("seller_marketplace.open_daily_ceiling_usd.%s must be 0 (none) or in [1, %d]", lvl, maxSellerCeilingUSD)
		}
	}
	if c.ReloadIntervalSeconds < 0 {
		return fmt.Errorf("seller_marketplace.reload_interval_seconds must be >= 0")
	}
	if d := c.MaxDiscountPercent; d != 0 && (d < 30 || d > 95) {
		return fmt.Errorf("seller_marketplace.max_discount_percent must be 0 (50) or in [30, 95]")
	}
	return nil
}
