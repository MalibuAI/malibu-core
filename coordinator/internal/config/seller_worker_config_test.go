package config

import (
	"testing"
	"time"
)

func TestValidateSellerPayoutWorker(t *testing.T) {
	ok := func() PayoutConfig {
		p := PayoutConfig{Enabled: true}
		p.SellerWorker.Enabled = true
		p.Security.SellerTreasuryAddress = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
		p.Security.SellerTreasuryWalletPath = "/etc/seller.wallet"
		return p
	}
	if err := validateSellerPayoutWorker(PayoutConfig{}); err != nil {
		t.Fatal("disabled worker must validate:", err)
	}
	if err := validateSellerPayoutWorker(ok()); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*PayoutConfig){
		"payout_disabled":  func(p *PayoutConfig) { p.Enabled = false },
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
