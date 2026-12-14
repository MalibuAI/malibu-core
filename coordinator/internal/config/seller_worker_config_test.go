package config

import (
	"strings"
	"testing"
	"time"
)

func TestValidateSellerPayoutWorker(t *testing.T) {
	ok := func() PayoutConfig {
		p := PayoutConfig{Enabled: true}
		p.SellerWorker.Enabled = true
		p.Security.SellerTreasuryAddress = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
		p.Security.SellerTreasuryWalletPath = "/etc/seller.wallet"
		p.Security.RPCURLPrimary, p.Security.RPCURLSecondary = "https://rpc-a.example", "https://rpc-b.example/v1"
		p.Tuning.RPCURLPrimaryPinSPKI, p.Tuning.RPCURLSecondaryPinSPKI = strings.Repeat("a", 64), strings.Repeat("b", 64)
		return p
	}
	if err := validateSellerPayoutWorker(PayoutConfig{}); err != nil {
		t.Fatal("disabled worker must validate:", err)
	}
	if err := validateSellerPayoutWorker(ok()); err != nil {
		t.Fatal(err)
	}
	decoupled := ok()
	decoupled.Enabled, decoupled.SellerWorker.MinConfirmations = false, 5
	if err := validateSellerPayoutWorker(decoupled); err != nil {
		t.Fatal("seller worker must not require provider payouts:", err)
	}
	if !decoupled.SellerPayoutsActive() || decoupled.SellerWorker.SellerMinConfirmations() != 5 || (PayoutConfig{}).SellerPayoutsActive() || (SellerPayoutWorkerConfig{}).SellerMinConfirmations() != DefaultSellerMinConfirmations {
		t.Fatal("seller payout helpers")
	}
	if err := validateSellerPayoutWorker(PayoutConfig{SellerWorker: SellerPayoutWorkerConfig{MinConfirmations: 1}}); err == nil {
		t.Fatal("min_confirmations below 2 must fail even with the worker off")
	}
	for name, mut := range map[string]func(*PayoutConfig){
		"treasury_bad":    func(p *PayoutConfig) { p.Security.SellerTreasuryAddress = "0x<placeholder>" },
		"treasury_is_hot": func(p *PayoutConfig) { p.Security.HotWalletAddress = strings.ToLower(p.Security.SellerTreasuryAddress) },
		"rpc_missing":     func(p *PayoutConfig) { p.Security.RPCURLSecondary = "" },
		"rpc_http":        func(p *PayoutConfig) { p.Security.RPCURLPrimary = "http://rpc-a.example" },
		"rpc_private_ip":  func(p *PayoutConfig) { p.Security.RPCURLPrimary = "https://10.0.0.1" },
		"rpc_same_host":   func(p *PayoutConfig) { p.Security.RPCURLSecondary = "https://RPC-A.example/other" },
		"pin_missing":     func(p *PayoutConfig) { p.Tuning.RPCURLSecondaryPinSPKI = "" },
		"pin_shared": func(p *PayoutConfig) {
			p.Tuning.RPCURLSecondaryPinSPKI = strings.ToUpper(p.Tuning.RPCURLPrimaryPinSPKI)
		},
		"host_dot":         func(p *PayoutConfig) { p.Security.RPCURLSecondary = "https://rpc-a.example./x" },
		"pin_malformed":    func(p *PayoutConfig) { p.Tuning.RPCURLPrimaryPinSPKI = "zz" },
		"confs_high":       func(p *PayoutConfig) { p.SellerWorker.MinConfirmations = 65 },
		"no_wallet":        func(p *PayoutConfig) { p.Security.SellerTreasuryWalletPath = " " },
		"no_treasury":      func(p *PayoutConfig) { p.Security.SellerTreasuryAddress = "" },
		"poll_low":         func(p *PayoutConfig) { p.SellerWorker.PollInterval = time.Second },
		"stuck_high":       func(p *PayoutConfig) { p.SellerWorker.StuckThreshold = 100 * time.Hour },
		"fee_negative":     func(p *PayoutConfig) { p.SellerWorker.MaxFeeWei = -1 },
		"fee_huge":         func(p *PayoutConfig) { p.SellerWorker.MaxFeeWei = 200_000_000_000 },
		"tip_over_max":     func(p *PayoutConfig) { p.SellerWorker.MaxPriorityFeeWei, p.SellerWorker.MaxFeeWei = 20, 10 },
		"tip_over_default": func(p *PayoutConfig) { p.SellerWorker.MaxPriorityFeeWei = 2_000_000_000 },
		"nonce_negative":   func(p *PayoutConfig) { p.SellerWorker.InitialNonce = -1 },
	} {
		p := ok()
		mut(&p)
		if err := validateSellerPayoutWorker(p); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}
