package config

import (
	"crypto/sha256"
	"math/big"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Standard BIP-32 Test Vector 1 master xpub/xprv (publicly published in BIP-0032).
const (
	testBIP32XPub = "xpub661MyMwAqRbcFtXgS5sYJABqqG9YLmC4Q1Rdap9gSE8NqtwybGhePY2gZ29ESFjqJoCu1Rupje8YtGqsefD265TMg7usUDFdp6W1EGMcet8"
	testBIP32XPrv = "xprv9s21ZrQH143K3QTDL4LXw2F7HEK3wJUD2nW2nRk4stbPy6cq3jPPqjiChkVvvNKmPGJxWUtg6LnF5kejMRNNU3TGtRBeJgk33yuGBxrMPHi"
)

func TestValidatePrepaid(t *testing.T) {
	const payTo, facilitator = "0x00000000000000000000000000000000000000aa", "https://pay.example"
	for name, tc := range map[string]struct {
		c  PrepaidConfig
		ok bool
	}{
		"off":            {PrepaidConfig{}, true},
		"two endpoints":  {PrepaidConfig{PayTo: payTo, FacilitatorURL: facilitator, RPCURLs: []string{"https://a.example", "https://b.example"}}, true},
		"one endpoint":   {PrepaidConfig{PayTo: payTo, FacilitatorURL: facilitator, RPCURLs: []string{"https://a.example"}}, false},
		"same host":      {PrepaidConfig{PayTo: payTo, FacilitatorURL: facilitator, RPCURLs: []string{"https://a.example/1", "https://A.example/2"}}, false},
		"plain http":     {PrepaidConfig{PayTo: payTo, FacilitatorURL: facilitator, RPCURLs: []string{"https://a.example", "http://b.example"}}, false},
		"bad address":    {PrepaidConfig{PayTo: "0x1", FacilitatorURL: facilitator, RPCURLs: []string{"https://a.example", "https://b.example"}}, false},
		"no facilitator": {PrepaidConfig{PayTo: payTo, FacilitatorURL: "", RPCURLs: []string{"https://a.example", "https://b.example"}}, false},
	} {
		if err := (Config{Prepaid: tc.c}).validatePrepaid(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSubscriptionBanMatchingDefaultsOff(t *testing.T) {
	for raw, want := range map[string]bool{"": false, "prepaid: {}": false, "prepaid: {subscription_ban_matching_enabled: true}": true} {
		cfg := Default()
		if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil || cfg.Prepaid.SubscriptionBanMatchingEnabled != want {
			t.Fatalf("%q: %v %v", raw, cfg.Prepaid.SubscriptionBanMatchingEnabled, err)
		}
	}
}

func TestValidatePrepaidTron(t *testing.T) {
	twoRPCs := []TronRPCEndpoint{
		{URL: "https://api.trongrid.io", APIKey: "k1", APIKeyHeader: "TRON-PRO-API-KEY"},
		{URL: "https://tron-alt.example.com"},
	}
	for name, tc := range map[string]struct {
		tron    PrepaidTronConfig
		ok      bool
		wantErr string
	}{
		"disabled when empty": {
			tron: PrepaidTronConfig{},
			ok:   true,
		},
		"valid watch-only xpub with defaults": {
			tron: PrepaidTronConfig{
				XPub:    testBIP32XPub,
				RPCURLs: twoRPCs,
			},
			ok: true,
		},
		"rejects xprv loudly": {
			tron: PrepaidTronConfig{
				XPub:    testBIP32XPrv,
				RPCURLs: twoRPCs,
			},
			ok:      false,
			wantErr: "xprv",
		},
		"rejects corrupted checksum xpub": {
			tron: PrepaidTronConfig{
				XPub:    testBIP32XPub[:len(testBIP32XPub)-1] + "9",
				RPCURLs: twoRPCs,
			},
			ok:      false,
			wantErr: "checksum",
		},
		"rejects single rpc": {
			tron: PrepaidTronConfig{
				XPub:    testBIP32XPub,
				RPCURLs: []TronRPCEndpoint{{URL: "https://api.trongrid.io"}},
			},
			ok:      false,
			wantErr: "at least two",
		},
		"rejects duplicate rpc host": {
			tron: PrepaidTronConfig{
				XPub: testBIP32XPub,
				RPCURLs: []TronRPCEndpoint{
					{URL: "https://api.trongrid.io/a"},
					{URL: "https://API.TRONGRID.IO/b"},
				},
			},
			ok:      false,
			wantErr: "own host",
		},
		"rejects plain http rpc": {
			tron: PrepaidTronConfig{
				XPub: testBIP32XPub,
				RPCURLs: []TronRPCEndpoint{
					{URL: "https://api.trongrid.io"},
					{URL: "http://tron-alt.example.com"},
				},
			},
			ok:      false,
			wantErr: "https",
		},
		"rejects invalid usdt contract": {
			tron: PrepaidTronConfig{
				XPub:         testBIP32XPub,
				USDTContract: "0x0000000000000000000000000000000000000001",
				RPCURLs:      twoRPCs,
			},
			ok:      false,
			wantErr: "usdt_contract",
		},
		"rejects negative confirmations": {
			tron: PrepaidTronConfig{
				XPub:             testBIP32XPub,
				RPCURLs:          twoRPCs,
				MinConfirmations: -1,
			},
			ok:      false,
			wantErr: "min_confirmations",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := (Config{Prepaid: PrepaidConfig{Tron: tc.tron}}).validatePrepaid()
			if (err == nil) != tc.ok {
				t.Fatalf("got err=%v, want ok=%v", err, tc.ok)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr))) {
				t.Fatalf("err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestPrepaidTronYAMLAndEnvResolve(t *testing.T) {
	t.Setenv("TEST_TRON_XPUB", testBIP32XPub)
	t.Setenv("TEST_TRON_API_KEY", "secret-grid-key")

	raw := `
prepaid:
  tron:
    xpub: "env:TEST_TRON_XPUB"
    rpc_urls:
      - url: "https://api.trongrid.io"
        api_key: "env:TEST_TRON_API_KEY"
      - "https://tron-alt.example.com"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if err := cfg.resolveEnv(); err != nil {
		t.Fatalf("resolveEnv: %v", err)
	}
	if cfg.Prepaid.Tron.XPub != testBIP32XPub {
		t.Fatalf("xpub not resolved")
	}
	if len(cfg.Prepaid.Tron.RPCURLs) != 2 {
		t.Fatalf("got %d rpc_urls, want 2", len(cfg.Prepaid.Tron.RPCURLs))
	}
	if cfg.Prepaid.Tron.RPCURLs[0].APIKey != "secret-grid-key" {
		t.Fatalf("api_key not resolved: %q", cfg.Prepaid.Tron.RPCURLs[0].APIKey)
	}
	if cfg.Prepaid.Tron.RPCURLs[1].URL != "https://tron-alt.example.com" {
		t.Fatalf("string rpc_url not parsed: %q", cfg.Prepaid.Tron.RPCURLs[1].URL)
	}
	if cfg.Prepaid.Tron.EffectiveUSDTContract() != DefaultTronUSDTContract {
		t.Fatalf("default usdt_contract = %q", cfg.Prepaid.Tron.EffectiveUSDTContract())
	}
	if cfg.Prepaid.Tron.EffectiveMinConfirmations() != DefaultTronMinConfirmations {
		t.Fatalf("default min_confirmations = %d", cfg.Prepaid.Tron.EffectiveMinConfirmations())
	}
	if cfg.Prepaid.Tron.EffectiveMinDepositCredits() != DefaultTronMinDepositCredits {
		t.Fatalf("default min_deposit_credits = %d", cfg.Prepaid.Tron.EffectiveMinDepositCredits())
	}
	if err := cfg.validatePrepaid(); err != nil {
		t.Fatalf("validatePrepaid: %v", err)
	}
}

func TestValidatePrepaidStripe(t *testing.T) {
	tests := []struct {
		name   string
		stripe PrepaidStripeConfig
		ok     bool
	}{
		{name: "disabled", stripe: PrepaidStripeConfig{}, ok: true},
		{name: "webhook_without_secret", stripe: PrepaidStripeConfig{WebhookSecret: "whsec_test123"}, ok: false},
		{name: "valid_test_key", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_test123"}, ok: true},
		{name: "valid_live_key", stripe: PrepaidStripeConfig{SecretKey: "sk_live_123456", WebhookSecret: "whsec_live123", SuccessURL: "https://malibu.ai/console?ok=1", CancelURL: "https://malibu.ai/console?cancel=1"}, ok: true},
		{name: "bad_key_prefix", stripe: PrepaidStripeConfig{SecretKey: "pk_live_123456", WebhookSecret: "whsec_test123"}, ok: false},
		{name: "missing_webhook_secret", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456"}, ok: false},
		{name: "bad_webhook_prefix", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "secret_123"}, ok: false},
		{name: "http_api_base", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", APIBaseURL: "http://api.stripe.com"}, ok: false},
		{name: "http_success_url", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", SuccessURL: "http://malibu.ai/ok"}, ok: false},
		{name: "subcent_min_topup", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", MinTopUpCredits: 10_000_001}, ok: false},
		{name: "min_gt_max", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", MinTopUpCredits: 20_000_000, MaxTopUpCredits: 10_000_000}, ok: false},
		{name: "bad_tolerance", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", WebhookToleranceSeconds: 7200}, ok: false},
		{name: "trial_card_list", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", UnlimitedTrialCardListID: "rsl_123abc"}, ok: true},
		{name: "bad_trial_card_list", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", UnlimitedTrialCardListID: "trial_used_cards"}, ok: false},
		{name: "ban_card_list", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", UnlimitedTrialCardListID: "rsl_123abc", SubscriptionBanCardListID: "rsl_456"}, ok: true},
		{name: "bad_ban_card_list", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", SubscriptionBanCardListID: "cards"}, ok: false},
		{name: "ban_card_list_is_trial_list", stripe: PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_123", UnlimitedTrialCardListID: "rsl_123abc", SubscriptionBanCardListID: "rsl_123abc"}, ok: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := (Config{Prepaid: PrepaidConfig{Stripe: tc.stripe}}).validatePrepaid()
			if (err == nil) != tc.ok {
				t.Fatalf("validatePrepaid() err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestPrepaidStripeYAMLAndEnvResolve(t *testing.T) {
	t.Setenv("TEST_STRIPE_SK", "sk_test_env_secret")
	t.Setenv("TEST_STRIPE_WHSEC", "whsec_env_secret")

	raw := `
prepaid:
  stripe:
    secret_key: "env:TEST_STRIPE_SK"
    webhook_secret: "env:TEST_STRIPE_WHSEC"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if err := cfg.resolveEnv(); err != nil {
		t.Fatalf("resolveEnv: %v", err)
	}
	if !cfg.Prepaid.Stripe.Enabled() || cfg.Prepaid.Stripe.LiveMode() {
		t.Fatalf("expected enabled test mode, got enabled=%v live=%v", cfg.Prepaid.Stripe.Enabled(), cfg.Prepaid.Stripe.LiveMode())
	}
	if cfg.Prepaid.Stripe.EffectiveMinTopUpCredits() != DefaultStripeMinTopUpCredits {
		t.Fatalf("default min_topup_credits = %d, want %d", cfg.Prepaid.Stripe.EffectiveMinTopUpCredits(), DefaultStripeMinTopUpCredits)
	}
	if cfg.Prepaid.Stripe.EffectiveMaxTopUpCredits() != DefaultStripeMaxTopUpCredits {
		t.Fatalf("default max_topup_credits = %d, want %d", cfg.Prepaid.Stripe.EffectiveMaxTopUpCredits(), DefaultStripeMaxTopUpCredits)
	}
	if err := cfg.validatePrepaid(); err != nil {
		t.Fatalf("validatePrepaid: %v", err)
	}
}

func TestValidatePrepaidBaseHD(t *testing.T) {
	twoRPCs := []string{"https://base-a.example", "https://base-b.example"}
	for name, tc := range map[string]struct {
		cfg     PrepaidConfig
		ok      bool
		wantErr string
	}{
		"disabled when empty": {
			cfg: PrepaidConfig{},
			ok:  true,
		},
		"valid watch-only xpub with two RPCs and no PayTo": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub},
			},
			ok: true,
		},
		"rejects xprv loudly": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPrv},
			},
			ok:      false,
			wantErr: "xprv",
		},
		"rejects single rpc_url": {
			cfg: PrepaidConfig{
				RPCURLs: []string{"https://base-a.example"},
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub},
			},
			ok:      false,
			wantErr: "at least two",
		},
		"rejects duplicate rpc_url host": {
			cfg: PrepaidConfig{
				RPCURLs: []string{"https://base-a.example/1", "https://BASE-A.example/2"},
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub},
			},
			ok:      false,
			wantErr: "at least two",
		},
		"rejects same xpub as tron": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub},
				Tron: PrepaidTronConfig{
					XPub: testBIP32XPub,
					RPCURLs: []TronRPCEndpoint{
						{URL: "https://tron-a.example"},
						{URL: "https://tron-b.example"},
					},
				},
			},
			ok:      false,
			wantErr: "distinct",
		},
		"rejects negative min_deposit_credits": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub, MinDepositCredits: -1},
			},
			ok:      false,
			wantErr: "min_deposit_credits",
		},
		"rejects min_confirmations == 1": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub, MinConfirmations: 1},
			},
			ok:      false,
			wantErr: "min_confirmations",
		},
		"accepts min_confirmations == 0 (default)": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub, MinConfirmations: 0},
			},
			ok: true,
		},
		"accepts min_confirmations == 2": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: testBIP32XPub, MinConfirmations: 2},
			},
			ok: true,
		},
		"rejects spoofed-header xpub sharing tron key material": {
			cfg: PrepaidConfig{
				RPCURLs: twoRPCs,
				BaseHD:  PrepaidBaseHDConfig{XPub: spoofXPubHeader(t, testBIP32XPub)},
				Tron: PrepaidTronConfig{
					XPub: testBIP32XPub,
					RPCURLs: []TronRPCEndpoint{
						{URL: "https://tron-a.example"},
						{URL: "https://tron-b.example"},
					},
				},
			},
			ok:      false,
			wantErr: "distinct",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := (Config{Prepaid: tc.cfg}).validatePrepaid()
			if (err == nil) != tc.ok {
				t.Fatalf("got err=%v, want ok=%v", err, tc.ok)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr))) {
				t.Fatalf("err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// spoofXPubHeader flips depth in a valid BIP-32 xpub while preserving chain_code and pubkey.
func spoofXPubHeader(t *testing.T, xpub string) string {
	t.Helper()
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	num := big.NewInt(0)
	base := big.NewInt(58)
	for _, r := range xpub {
		idx := strings.IndexRune(alphabet, r)
		if idx < 0 {
			t.Fatalf("invalid base58 rune %q", r)
		}
		num.Mul(num, base)
		num.Add(num, big.NewInt(int64(idx)))
	}
	raw := num.Bytes()
	if len(raw) != 82 {
		t.Fatalf("decoded len = %d, want 82", len(raw))
	}
	payload := append([]byte(nil), raw[:78]...)
	payload[4] ^= 0x01 // change depth byte only; bytes [13:78] stay identical
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	full := append(payload, h2[:4]...)
	v := new(big.Int).SetBytes(full)
	rem := new(big.Int)
	var out []byte
	for v.Sign() > 0 {
		v.DivMod(v, base, rem)
		out = append(out, alphabet[rem.Int64()])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

func TestPrepaidBaseHDYAMLAndEnvResolve(t *testing.T) {
	t.Setenv("TEST_BASE_XPUB", testBIP32XPub)
	raw := `
prepaid:
  rpc_urls:
    - "https://base-a.example"
    - "https://base-b.example"
  base_hd:
    xpub: "env:TEST_BASE_XPUB"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if err := cfg.resolveEnv(); err != nil {
		t.Fatalf("resolveEnv: %v", err)
	}
	if cfg.Prepaid.BaseHD.XPub != testBIP32XPub {
		t.Fatalf("base_hd xpub not resolved")
	}
	if cfg.Prepaid.BaseHD.EffectiveMinConfirmations() != DefaultBaseHDMinConfirmations {
		t.Fatalf("default min_confirmations = %d", cfg.Prepaid.BaseHD.EffectiveMinConfirmations())
	}
	if cfg.Prepaid.BaseHD.EffectiveMinDepositCredits() != DefaultBaseHDMinDepositCredits {
		t.Fatalf("default min_deposit_credits = %d", cfg.Prepaid.BaseHD.EffectiveMinDepositCredits())
	}
	if err := cfg.validatePrepaid(); err != nil {
		t.Fatalf("validatePrepaid: %v", err)
	}
}

func TestPrepaidStripeTopUpLimits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		yaml       string
		day, month int64
		ok         bool
	}{
		{"unset", ``, 500_000_000, 2_000_000_000, true},
		{"off", "topup_limit_24h_credits: 0\ntopup_limit_30d_credits: 0", 0, 0, true},
		{"set", "topup_limit_24h_credits: 9000000\ntopup_limit_30d_credits: 50000000", 9_000_000, 50_000_000, true},
		{"negative", "topup_limit_24h_credits: -1", -1, 2_000_000_000, false},
		{"below the minimum top-up", "topup_limit_30d_credits: 8990000", 500_000_000, 8_990_000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stripe := PrepaidStripeConfig{SecretKey: "sk_test_123456", WebhookSecret: "whsec_test123"}
			if err := yaml.Unmarshal([]byte(tc.yaml), &stripe); err != nil {
				t.Fatal(err)
			}
			if stripe.EffectiveTopUpLimit24hCredits() != tc.day || stripe.EffectiveTopUpLimit30dCredits() != tc.month {
				t.Fatalf("limits %d / %d", stripe.EffectiveTopUpLimit24hCredits(), stripe.EffectiveTopUpLimit30dCredits())
			}
			if err := (Config{Prepaid: PrepaidConfig{Stripe: stripe}}).validatePrepaid(); (err == nil) != tc.ok {
				t.Fatalf("validatePrepaid() err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
