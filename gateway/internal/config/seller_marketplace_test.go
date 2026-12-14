package config

import (
	"strings"
	"testing"
)

func TestSellerMarketplaceConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  SellerMarketplaceConfig
		want string
	}{
		{"off ignores the rest", SellerMarketplaceConfig{ProxyURL: "ftp://x"}, ""},
		{"on needs a db path", SellerMarketplaceConfig{Enabled: true}, "db_path"},
		{"on needs isolated egress", SellerMarketplaceConfig{Enabled: true, DBPath: "/data/seller.db"}, "isolated seller egress"},
		{"on with shared egress allowed", SellerMarketplaceConfig{Enabled: true, DBPath: "/data/seller.db", AllowSharedEgress: true}, ""},
		{"socks5 proxy", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", ProxyURL: "socks5://proxy:1080"}, ""},
		{"bad proxy scheme", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", ProxyURL: "ftp://proxy"}, "proxy_url"},
		{"proxy without host", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", ProxyURL: "http://"}, "proxy_url"},
		{"proxy credentials over http", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", ProxyURL: "http://u:p@proxy:3128"}, "credentials"},
		{"bad egress ip", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", LocalEgressIP: "nope"}, "local_egress_ip"},
		{"negative reload", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true, ReloadIntervalSeconds: -1}, "reload_interval_seconds"},
	}
	for _, tc := range cases {
		err := tc.cfg.validate()
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("%s: err=%v want %q", tc.name, err, tc.want)
		}
	}
}

func TestSellerMarketplaceProxyURLFromEnv(t *testing.T) {
	t.Setenv("SELLER_PROXY_TEST", "http://proxy.example:3128")
	c := SellerMarketplaceConfig{Enabled: true, ProxyURL: "env:SELLER_PROXY_TEST"}
	if err := c.resolveEnv(); err != nil || c.ProxyURL != "http://proxy.example:3128" {
		t.Fatalf("proxy=%q err=%v", c.ProxyURL, err)
	}
}
