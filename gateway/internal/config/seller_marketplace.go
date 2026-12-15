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
// the ledger client uses coordinator.buyer_url and coordinator.service_token.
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
	// self_serve: false, and openSellerMarket logs the partner-only mode and
	// partner count at startup. While false, only accounts in PartnerAccounts
	// may discover, list, re-check or resume offers, and routing skips every
	// other seller's offers.
	SelfServe bool `yaml:"self_serve"`
	// PartnerAccounts is a comma-separated list of partner seller account IDs
	// (operator-set; may be env:NAME, so IDs stay out of committed config;
	// case-insensitive "none" is treated as empty).
	PartnerAccounts string `yaml:"partner_accounts"`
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
	if c.ReloadIntervalSeconds < 0 {
		return fmt.Errorf("seller_marketplace.reload_interval_seconds must be >= 0")
	}
	return nil
}
