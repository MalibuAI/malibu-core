package sellermarket

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// SPEC-056 v0.4.11: whole-number discounts 5..80 map to cost_multiplier_bps 9500..2000.
func TestDiscountBpsBounds(t *testing.T) {
	for _, c := range []struct {
		pct, bps int
		ok       bool
	}{{4, 0, false}, {5, 9500, true}, {50, 5000, true}, {80, 2000, true}, {81, 0, false}, {0, 0, false}, {-5, 0, false}, {100, 0, false}} {
		bps, ok := DiscountBps(c.pct)
		if bps != c.bps || ok != c.ok {
			t.Fatalf("DiscountBps(%d) = %d, %v; want %d, %v", c.pct, bps, ok, c.bps, c.ok)
		}
	}
	if MaxCostMultiplierBps != BpsDenominator-MarketplaceFeeBps || DefaultBuybackBps != 9500 || MinCostMultiplierBps != 2000 {
		t.Fatalf("fee floor: max %d buyback %d min %d", MaxCostMultiplierBps, DefaultBuybackBps, MinCostMultiplierBps)
	}
}

// SPEC-056 v0.4.11: the seller share follows the multiplier down to 20% and never
// exceeds 95%.
func TestStoreDiscountRangeAndSellerShare(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for i, c := range []struct {
		bps    int
		ok     bool
		earned int64
	}{{1_999, false, 0}, {2_000, true, 2_000}, {5_000, true, 5_000}, {9_500, true, 9_500}, {9_501, false, 0}} {
		o := testOffer("off_r"+string(rune('a'+i)), "acct_a", "fpr"+string(rune('a'+i)))
		o.PricingMode, o.CostMultiplierBps = PricingModeCostMultiplier, c.bps
		got, err := s.CreateOffer(ctx, o)
		if c.ok != (err == nil) {
			t.Fatalf("bps %d: err %v", c.bps, err)
		}
		if c.ok && got.SellerEarnedCredits(10_000) != c.earned {
			t.Fatalf("bps %d earns %d of 10000, want %d", c.bps, got.SellerEarnedCredits(10_000), c.earned)
		}
	}
	// A buyback offer earns the 95% ceiling.
	o, err := s.CreateOffer(ctx, testOffer("off_bb", "acct_a", "fpbb"))
	if err != nil || o.SellerEarnedCredits(10_000) != 9_500 {
		t.Fatalf("buyback: %v %d", err, o.SellerEarnedCredits(10_000))
	}
}

// SPEC-056 v0.4.11: the store refuses an offer without the acknowledgements and
// keeps them on read.
func TestStoreCreateOfferRequiresAndKeepsAcks(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	cases := map[string]func(*Offer){
		"version":      func(o *Offer) { o.TermsVersion = "" },
		"provider_ack": func(o *Offer) { o.AckProviderTermsAt = time.Time{} },
		"persists_ack": func(o *Offer) { o.AckPersistsStateAt = time.Time{} },
	}
	for name, strip := range cases {
		o := testOffer("off_"+name, "acct_a", "fp_"+name)
		strip(&o)
		if _, err := s.CreateOffer(ctx, o); !errors.Is(err, ErrTermsAckRequired) {
			t.Fatalf("%s missing: want ErrTermsAckRequired, got %v", name, err)
		}
	}
	if _, err := s.CreateOffer(ctx, testOffer("off_ok", "acct_a", "fp_ok")); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetOffer(ctx, "off_ok")
	if err != nil || got.TermsVersion != SellerTermsVersion || !got.AckProviderTermsAt.Equal(testAckAt) || !got.AckPersistsStateAt.Equal(testAckAt) {
		t.Fatalf("acks not kept: %+v %v", got, err)
	}
}

// A database written by the previous release (user_version 2, no ack
// columns, an existing offer) opens: the columns are added without changing
// user_version, the old offer reads with empty acks, and reopening is a no-op.
func TestStoreAddsAckColumnsToPreviousReleaseDB(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "seller.db")
	db, err := sql.Open("sqlite", sellerSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range storeMigrations {
		if _, err := db.ExecContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO seller_offers (id, seller_account_id, provider_id, base_url, route_kind, model, upstream_model,
	encrypted_key, key_fingerprint, key_last4, pricing_mode, cost_multiplier_bps, status, created_at, updated_at)
VALUES ('off_old', 'acct_a', 'openai', 'https://api.openai.com/v1', 'openai', 'gpt-5.1', 'gpt-5.1',
	'ct', 'fp_old', 'abcd', 'buyback', 9000, 'active', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if len(storeMigrations) != 2 {
		t.Fatalf("this test models the previous release at user_version 2; update it for %d migrations", len(storeMigrations))
	}

	for range 2 {
		s, err := OpenStore(ctx, path)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		var v int
		if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil || v != 2 {
			t.Fatalf("user_version = %d, %v; want 2", v, err)
		}
		old, err := s.GetOffer(ctx, "off_old")
		if err != nil || old.TermsVersion != "" || !old.AckProviderTermsAt.IsZero() || !old.AckPersistsStateAt.IsZero() {
			t.Fatalf("legacy offer: %+v %v", old, err)
		}
		// Buyback offers now earn the 95% share whatever the stored bps.
		if old.SellerEarnedCredits(10_000) != 9_500 {
			t.Fatalf("legacy buyback earns %d", old.SellerEarnedCredits(10_000))
		}
		// A legacy row without acks can still be repriced and paused.
		bps, mode, paused := 6_000, PricingModeCostMultiplier, OfferStatusInactive
		up, err := s.UpdateOffer(ctx, "acct_a", "off_old", OfferPatch{PricingMode: &mode, CostMultiplierBps: &bps, Status: &paused})
		if err != nil || up.CostMultiplierBps != 6_000 || up.Status != OfferStatusInactive || up.TermsVersion != "" {
			t.Fatalf("patch legacy offer: %+v %v", up, err)
		}
		active, buyback := OfferStatusActive, PricingModeBuyback
		if _, err := s.UpdateOffer(ctx, "acct_a", "off_old", OfferPatch{Status: &active, PricingMode: &buyback}); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
}

// Shares below the old 50% floor sort cheapest first.
func TestSortOffersByPriceDeepDiscountsFirst(t *testing.T) {
	mk := func(id string, mode string, bps int) Offer {
		return Offer{ID: id, PricingMode: mode, CostMultiplierBps: bps, CreatedAt: testAckAt}
	}
	offers := []Offer{mk("bb", PricingModeBuyback, DefaultBuybackBps), mk("d50", PricingModeCostMultiplier, 5000), mk("d80", PricingModeCostMultiplier, 2000), mk("d5", PricingModeCostMultiplier, 9500)}
	sortOffersByPrice(offers, nil)
	var got []string
	for _, o := range offers {
		got = append(got, o.ID)
	}
	if want := []string{"d80", "d50", "d5", "bb"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", got, want)
	}
}
