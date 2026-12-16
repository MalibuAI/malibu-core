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
		{"discount cap unset", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true}, ""},
		{"discount cap 30", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true, MaxDiscountPercent: 30}, ""},
		{"discount cap 95", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true, MaxDiscountPercent: 95}, ""},
		{"discount cap 96", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true, MaxDiscountPercent: 96}, "max_discount_percent"},
		{"discount cap 29", SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true, MaxDiscountPercent: 29}, "max_discount_percent"},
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

func TestSellerMarketplacePartnerAccounts(t *testing.T) {
	c := SellerMarketplaceConfig{Enabled: true, PartnerAccounts: " acct_a, acct_b ,,acct_a"}
	got := c.PartnerAccountSet()
	if _, ok := got["acct_a"]; len(got) != 2 || !ok {
		t.Fatalf("partner set = %v", got)
	}
	if err := (SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true, PartnerAccounts: "acct a"}).validate(); err == nil || !strings.Contains(err.Error(), "partner_accounts") {
		t.Fatalf("inner whitespace must be refused: %v", err)
	}
	t.Setenv("TEST_SELLER_PARTNERS", "acct_env")
	c = SellerMarketplaceConfig{Enabled: true, PartnerAccounts: "env:TEST_SELLER_PARTNERS"}
	if err := c.resolveEnv(); err != nil || c.PartnerAccounts != "acct_env" {
		t.Fatalf("env partner list: %q %v", c.PartnerAccounts, err)
	}
	c = SellerMarketplaceConfig{Enabled: true, PartnerAccounts: "env:TEST_SELLER_PARTNERS_UNSET"}
	if err := c.resolveEnv(); err != nil || len(c.PartnerAccountSet()) != 0 {
		t.Fatalf("an unset partner variable means no partners, not a failed start: %q %v", c.PartnerAccounts, err)
	}
	for _, raw := range []string{"none", "NONE", " None "} {
		nc := SellerMarketplaceConfig{Enabled: true, DBPath: "s.db", AllowSharedEgress: true, PartnerAccounts: raw}
		if err := nc.validate(); err != nil {
			t.Fatalf("%q validate: %v", raw, err)
		}
		if got := nc.PartnerAccountSet(); len(got) != 0 {
			t.Fatalf("%q partner set = %v, want empty", raw, got)
		}
	}
	mixed := SellerMarketplaceConfig{Enabled: true, PartnerAccounts: "none, acct_a , NONE,acct_b"}
	got = mixed.PartnerAccountSet()
	if _, okA := got["acct_a"]; !okA || len(got) != 2 {
		t.Fatalf("mixed none partner set = %v", got)
	}
	if _, okB := got["acct_b"]; !okB {
		t.Fatalf("mixed none partner set missing acct_b = %v", got)
	}
}

func TestSellerCeilingDefaultsAndBounds(t *testing.T) {
	var c SellerCeilingUSD
	if c.For("new") != 25 || c.For("established") != 150 || c.For("trusted") != 0 || c.For("bogus") != 25 {
		t.Fatalf("defaults: %v %v %v", c.For("new"), c.For("established"), c.For("trusted"))
	}
	ten := 10.0
	c.New = &ten
	if c.For("new") != 10 {
		t.Fatalf("override: %v", c.For("new"))
	}
	base := SellerMarketplaceConfig{Enabled: true, DBPath: "x.db", AllowSharedEgress: true}
	if err := base.validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for _, bad := range []float64{-1, 0.5, 2_000_000} {
		cfg := base
		v := bad
		cfg.OpenDailyCeilingUSD.Established = &v
		if err := cfg.validate(); err == nil {
			t.Fatalf("ceiling %v must be refused", bad)
		}
	}
}
