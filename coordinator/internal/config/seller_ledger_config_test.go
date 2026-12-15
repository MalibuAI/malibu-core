package config

import (
	"strings"
	"testing"
)

func TestSellerLedgerDefaultsAndValidation(t *testing.T) {
	cfg := validTestConfig()
	if got := cfg.SellerLedger.HoldHours; got != (SellerLevelValues{New: 72, Established: 24, Trusted: 0}) {
		t.Fatalf("hold defaults = %+v", got)
	}
	if got := cfg.SellerLedger.PayoutCap24hCredits; got != (SellerLevelValues{New: 25_000_000, Established: 150_000_000, Trusted: 500_000_000}) {
		t.Fatalf("cap defaults = %+v", got)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	cfg.SellerLedger.HoldHours.Established = -1
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "seller_ledger.hold_hours.established") {
		t.Fatalf("negative hold: %v", err)
	}
	cfg = validTestConfig()
	cfg.SellerLedger.PayoutCap24hCredits.New = 0
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "seller_ledger.payout_cap_24h_credits.new") {
		t.Fatalf("zero cap: %v", err)
	}
}

func TestSellerLedgerPartnerSeedList(t *testing.T) {
	for raw, want := range map[string]string{"": "", " none ": "", "NONE": "", "b, a ,b,,c": "a,b,c"} {
		if got := strings.Join(SellerLedgerConfig{PartnerSeedAccounts: raw}.PartnerSeedList(), ","); got != want {
			t.Fatalf("%q -> %q want %q", raw, got, want)
		}
	}
	bad := validTestConfig()
	bad.SellerLedger.PartnerSeedAccounts = " , ,"
	if bad.validateSellerLedger() == nil {
		t.Fatal("separator-only partner list must be refused")
	}
	t.Setenv("SELLER_SEED_TEST", "acct_1,acct_2")
	cfg := validTestConfig()
	cfg.SellerLedger.PartnerSeedAccounts = "env:SELLER_SEED_TEST"
	if err := cfg.resolveEnv(); err != nil || cfg.SellerLedger.PartnerSeedAccounts != "acct_1,acct_2" {
		t.Fatalf("env seed: %q %v", cfg.SellerLedger.PartnerSeedAccounts, err)
	}
}

func TestSellerPromotionDefaultsAndBounds(t *testing.T) {
	cfg := validTestConfig()
	if got := cfg.SellerLedger.Promotion; got != DefaultSellerPromotion() || got.EstablishedAfterDays != 7 || got.TrustedAfterDays != 14 || got.TrustedMinMaturedCredits != 100_000_000 {
		t.Fatalf("promotion defaults = %+v", got)
	}
	for _, bad := range []SellerPromotionConfig{
		{EstablishedAfterDays: 0, TrustedAfterDays: 14, TrustedMinMaturedCredits: 1},
		{EstablishedAfterDays: 7, TrustedAfterDays: 366, TrustedMinMaturedCredits: 1},
		{EstablishedAfterDays: 7, TrustedAfterDays: 14, TrustedMinMaturedCredits: 0},
	} {
		c := validTestConfig()
		c.SellerLedger.Promotion = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "seller_ledger.promotion") {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
}
