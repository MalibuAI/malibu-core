package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

type stubUnlimitedReaper struct {
	calls atomic.Int32
}

func (s *stubUnlimitedReaper) ReapStaleUnlimitedRoutedHolds(context.Context, time.Duration, int, time.Time) (int, error) {
	s.calls.Add(1)
	return 0, nil
}

func TestUnlimitedHoldReaperEnabled(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		want      bool
		wantValid bool
	}{
		{"", true, true},
		{"true", true, true},
		{"1", true, true},
		{"yes", true, true},
		{"on", true, true},
		{" TRUE ", true, true},
		{"false", false, true},
		{"0", false, true},
		{"no", false, true},
		{"off", false, true},
		{" FALSE ", false, true},
		{"typo", false, false},
	} {
		got, valid := unlimitedHoldReaperEnabled(tc.raw)
		if got != tc.want || valid != tc.wantValid {
			t.Fatalf("unlimitedHoldReaperEnabled(%q) = (%v, %v), want (%v, %v)", tc.raw, got, valid, tc.want, tc.wantValid)
		}
	}

	t.Setenv(unlimitedHoldReaperEnabledEnv, "false")
	stub := &stubUnlimitedReaper{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startUnlimitedRoutedHoldReaper(ctx, stub, nil, zerolog.Nop())
	time.Sleep(25 * time.Millisecond)
	if stub.calls.Load() != 0 {
		t.Fatalf("rollback-disabled unlimited hold reaper must not run, got %d calls", stub.calls.Load())
	}
}

func TestNewSellerTransferVerifierFailClosedSPKIAndHTTPS(t *testing.T) {
	p := strings.Repeat("a", 64)
	mk := func(m func(*config.Config)) *config.Config {
		c := &config.Config{}
		c.Payout.Enabled = true
		c.Payout.Security.RPCURLPrimary, c.Payout.Security.RPCURLSecondary = "https://rpc1.example.invalid", "https://rpc2.example.invalid"
		c.Payout.Tuning.RPCURLPrimaryPinSPKI, c.Payout.Tuning.RPCURLSecondaryPinSPKI = p, p
		if m != nil {
			m(c)
		}
		return c
	}
	if v, _, r := newSellerTransferVerifier(nil); v != nil || r != "nil_config" {
		t.Fatal(v, r)
	}
	for _, tc := range []struct {
		m func(*config.Config)
		r string
	}{
		{func(c *config.Config) { c.Payout.Security.RPCURLSecondary = "http://rpc2.example.invalid" }, "invalid_rpc_url_or_pin"},
		{func(c *config.Config) { c.Payout.Enabled = false }, "disabled_by_config"},
		{func(c *config.Config) { c.Payout.SellerWorker.MinConfirmations = 1 }, "verifier_init_error"},
		{func(c *config.Config) { c.Payout.Tuning.RPCURLSecondaryPinSPKI = "" }, "invalid_rpc_url_or_pin"},
		{func(c *config.Config) {
			c.Payout.Security.RPCURLSecondary, c.Payout.Tuning.RPCURLSecondaryPinSPKI = "", ""
		}, "fewer_than_two_rpcs"},
		{func(c *config.Config) { c.Payout.Security.RPCURLSecondary = "https://RPC1.example.invalid/?k=2" }, "duplicate_rpc_endpoint"},
		{func(c *config.Config) { c.Payout.Security.RPCURLSecondary = "https://rpc1.example.invalid:443/v1" }, "duplicate_rpc_endpoint"},
		{func(c *config.Config) { c.Payout.Security.RPCURLSecondary = "https://rpc1.example.invalid/v2" }, "duplicate_rpc_endpoint"},
	} {
		if v, _, r := newSellerTransferVerifier(mk(tc.m)); v != nil || r != tc.r {
			t.Fatalf("%s!=%q v=%v", r, tc.r, v)
		}
	}
	if v, ls, r := newSellerTransferVerifier(mk(nil)); v == nil || len(ls) != 2 || r != "" {
		t.Fatal(v, ls, r)
	}
	if v, _, r := newSellerTransferVerifier(mk(func(c *config.Config) { c.Payout.Enabled, c.Payout.SellerWorker.Enabled = false, true })); v == nil || r != "" {
		t.Fatalf("seller worker alone must build the verifier: %s", r)
	}
}

func TestValidSellerTreasuryAddress(t *testing.T) {
	const ok, hot = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	if g := validSellerTreasuryAddress(" " + strings.ToLower(ok) + " "); g != ok {
		t.Fatal(g)
	}
	for _, bad := range []string{"", "0x" + strings.Repeat("0", 40), "0xAbCd" + strings.Repeat("e", 36), "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913", "0x000000000000000000000000000000000000dEaD", "0x1234", "zzzz" + strings.Repeat("a", 38)} {
		if g := validSellerTreasuryAddress(bad); g != "" {
			t.Fatal(bad, g)
		}
	}
	if rt := resolveSellerPayoutRuntime(nil, zerolog.Nop(), nil); rt.verifier != nil || rt.treasury != "" {
		t.Fatal(rt)
	}
	c := &config.Config{}
	c.Payout.Enabled = true
	c.Payout.Security.RPCURLPrimary, c.Payout.Security.RPCURLSecondary = "https://rpc1.example.invalid", "https://rpc2.example.invalid"
	c.Payout.Tuning.RPCURLPrimaryPinSPKI, c.Payout.Tuning.RPCURLSecondaryPinSPKI = strings.Repeat("a", 64), strings.Repeat("b", 64)
	c.Payout.Security.HotWalletAddress = hot
	for _, bad := range []string{"", "bad", hot} {
		c.Payout.Security.SellerTreasuryAddress = bad
		if rt := resolveSellerPayoutRuntime(c, zerolog.Nop(), nil); rt.verifier != nil || rt.treasury != "" {
			t.Fatal(bad, rt)
		}
	}
	c.Payout.Security.SellerTreasuryAddress = ok
	if rt := resolveSellerPayoutRuntime(c, zerolog.Nop(), nil); rt.verifier == nil || rt.treasury != ok || rt.signer != nil || len(rt.rpcs) != 2 {
		t.Fatal(rt)
	}
}
