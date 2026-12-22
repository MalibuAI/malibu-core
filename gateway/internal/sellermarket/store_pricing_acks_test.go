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

// SPEC-056: whole-number discounts 30..95 map to cost_multiplier_bps 7000..500.
func TestDiscountBpsBounds(t *testing.T) {
	for _, c := range []struct {
		pct, bps int
		ok       bool
	}{{29, 0, false}, {30, 7000, true}, {50, 5000, true}, {80, 2000, true}, {95, 500, true}, {96, 0, false}, {5, 0, false}, {0, 0, false}, {-5, 0, false}, {100, 0, false}} {
		bps, ok := DiscountBps(c.pct)
		if bps != c.bps || ok != c.ok {
			t.Fatalf("DiscountBps(%d) = %d, %v; want %d, %v", c.pct, bps, ok, c.bps, c.ok)
		}
	}
	if MaxCostMultiplierBps != 7000 || MarketplaceFeeBps != 3000 || DefaultBuybackBps != 7000 || MinCostMultiplierBps != 500 {
		t.Fatalf("fee floor: max %d fee %d buyback %d min %d", MaxCostMultiplierBps, MarketplaceFeeBps, DefaultBuybackBps, MinCostMultiplierBps)
	}
}

// SPEC-056: the seller share follows the multiplier from 5% (500 bps, 95%
// discount) to 70% (7000 bps, 30% discount), rounds down without overpaying,
// and buyback mode is retired for new offers.
func TestStoreDiscountRangeAndSellerShare(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for i, c := range []struct {
		bps    int
		ok     bool
		earned int64
	}{{499, false, 0}, {500, true, 500}, {2_000, true, 2_000}, {5_000, true, 5_000}, {7_000, true, 7_000}, {7_001, false, 0}, {9_500, false, 0}} {
		o := testOffer("off_r"+string(rune('a'+i)), "acct_a", "fpr"+string(rune('a'+i)))
		o.PricingMode, o.CostMultiplierBps = PricingModeCostMultiplier, c.bps
		got, err := s.CreateOffer(ctx, o)
		if c.ok != (err == nil) {
			t.Fatalf("bps %d: err %v", c.bps, err)
		}
		if c.ok {
			if got.SellerEarnedCredits(10_000) != c.earned {
				t.Fatalf("bps %d earns %d of 10000, want %d", c.bps, got.SellerEarnedCredits(10_000), c.earned)
			}
			// Exact rounding down and no-overpayment invariant across odd gross amounts.
			for _, gross := range []int64{0, 1, 7, 19, 9_999, 10_001, 1_000_001, 999_999_999_999} {
				earned := got.SellerEarnedCredits(gross)
				want := (gross/BpsDenominator)*int64(c.bps) + (gross%BpsDenominator)*int64(c.bps)/BpsDenominator
				if earned != want || earned < 0 || earned > gross {
					t.Fatalf("bps=%d gross=%d: earned=%d want=%d", c.bps, gross, earned, want)
				}
			}
		}
	}
	// Buyback mode is retired for new offers.
	bb := testOffer("off_bb", "acct_a", "fpbb")
	bb.PricingMode = PricingModeBuyback
	if _, err := s.CreateOffer(ctx, bb); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("buyback create: want ErrInvalidOffer, got %v", err)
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
		// On open, legacy buyback offers are automatically paused and excluded
		// from the order book until repriced into 30-95%.
		if old.Status != OfferStatusInactive {
			t.Fatalf("legacy buyback offer should be auto-paused on open, got status=%q", old.Status)
		}
		if activeOffers, err := s.ListActiveOffers(ctx); err != nil || len(activeOffers) != 0 {
			t.Fatalf("legacy buyback offer must not appear in ListActiveOffers: %+v %v", activeOffers, err)
		}
		// Reactivating without repricing is refused.
		active := OfferStatusActive
		if _, err := s.UpdateOffer(ctx, "acct_a", "off_old", OfferPatch{Status: &active}); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("reactivating unrepriced buyback offer must fail, got %v", err)
		}
		// Repricing into 30-95% and activating succeeds, even without acks.
		bps, mode := 6_000, PricingModeCostMultiplier
		up, err := s.UpdateOffer(ctx, "acct_a", "off_old", OfferPatch{PricingMode: &mode, CostMultiplierBps: &bps, Status: &active})
		if err != nil || up.CostMultiplierBps != 6_000 || up.Status != OfferStatusActive || up.TermsVersion != "" {
			t.Fatalf("patch legacy offer into range: %+v %v", up, err)
		}
		// Switching back to retired buyback is rejected.
		buyback := PricingModeBuyback
		if _, err := s.UpdateOffer(ctx, "acct_a", "off_old", OfferPatch{PricingMode: &buyback}); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("switching back to buyback must fail, got %v", err)
		}
		// Reset row back to legacy buyback for the second loop iteration (idempotency check).
		if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET pricing_mode = 'buyback', cost_multiplier_bps = 9000, status = 'active' WHERE id = 'off_old'`); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
}

// Pre-existing offers with discount < 30% (cost_multiplier_bps > 7000) are
// auto-paused on open, excluded from ListActiveOffers/OrderBook, and retired
// out-of-range offers restore as inactive until repriced.
func TestLegacyOutOfRangeOffersExcludedUntilRepriced(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "seller.db")
	s, err := OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// Seed an out-of-range active offer (10% discount = 9000 bps) and a retired buyback offer.
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO seller_offers (id, seller_account_id, provider_id, base_url, route_kind, model, upstream_model,
	encrypted_key, key_fingerprint, key_last4, pricing_mode, cost_multiplier_bps, status, created_at, updated_at)
VALUES
	('off_hi', 'acct_a', 'openai', 'https://api.openai.com/v1', 'openai', 'gpt-5.1', 'gpt-5.1', 'ct', 'fp_hi', 'abcd', 'cost_multiplier', 9000, 'active', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
	('off_ret', 'acct_a', 'openai', 'https://api.openai.com/v1', 'openai', 'gpt-5.1-mini', 'gpt-5.1-mini', 'ct', 'fp_ret', 'efgh', 'buyback', 9500, 'system:chronic_failure', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s, err = OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hi, err := s.GetOffer(ctx, "off_hi")
	if err != nil || hi.Status != OfferStatusInactive {
		t.Fatalf("off_hi should be auto-paused, got %+v %v", hi, err)
	}
	// Startup auto-pause records a health event for the paused offer.
	events, err := s.ListHealthLog(ctx, "acct_a", 10)
	if err != nil || len(events) != 1 || events[0].OfferID != "off_hi" || events[0].Reason != "offer_paused_pricing_out_of_range_reprice_30_95" {
		t.Fatalf("auto-pause health log = %+v, %v", events, err)
	}
	// Even if a row is forced active in SQL (e.g. from an older image), ListActiveOffers and OrderBook exclude it.
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET status = 'active' WHERE id = 'off_hi'`); err != nil {
		t.Fatal(err)
	}
	// A non-price edit on an active out-of-range offer fails with ErrInvalidPricing, while pausing it succeeds.
	rpm := 10
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_hi", OfferPatch{RPMCap: &rpm}); !errors.Is(err, ErrInvalidPricing) {
		t.Fatalf("non-price patch on active out-of-range offer: want ErrInvalidPricing, got %v", err)
	}
	paused := OfferStatusInactive
	if got, err := s.UpdateOffer(ctx, "acct_a", "off_hi", OfferPatch{Status: &paused}); err != nil || got.Status != OfferStatusInactive {
		t.Fatalf("pause active out-of-range offer: got %+v, %v", got, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET status = 'active' WHERE id = 'off_hi'`); err != nil {
		t.Fatal(err)
	}
	if list, err := s.ListActiveOffers(ctx); err != nil || len(list) != 0 {
		t.Fatalf("ListActiveOffers must exclude >7000 bps offer: %+v %v", list, err)
	}
	// OrderBook.eligibleLocked also rejects out-of-range offers defensively.
	b := NewOrderBook(s, nil, nil, DefaultReloadInterval)
	b.mu.Lock()
	hi.Status = OfferStatusActive
	b.byID[hi.ID] = hi
	b.byModel[modelKey(hi.Model)] = []Offer{hi}
	b.wallet["acct_a"] = cachedWallet{address: "0x1111111111111111111111111111111111111111", fetchedAt: time.Now().UTC()}
	b.mu.Unlock()
	if got := b.SelectOffers([]string{"gpt-5.1"}, ""); len(got) != 0 {
		t.Fatalf("OrderBook must exclude out-of-range offer, got %+v", got)
	}
	// Restoring a retired legacy buyback offer transitions it to inactive (not active) until repriced
	// and records the reprice-required reason in the health log.
	restored, err := s.RestoreOfferTx(ctx, "acct_a", "off_ret", time.Now().UTC())
	if err != nil || restored.Status != OfferStatusInactive || !restored.Healthy {
		t.Fatalf("retired legacy offer must restore as inactive, got %+v %v", restored, err)
	}
	events, err = s.ListHealthLog(ctx, "acct_a", 10)
	if err != nil || len(events) < 2 || events[0].Reason != "check_again_probe_succeeded_reprice_required" {
		t.Fatalf("restore health log = %+v, %v", events, err)
	}
}

// Shares down to 5% (95% discount, 500 bps) sort cheapest first.
func TestSortOffersByPriceDeepDiscountsFirst(t *testing.T) {
	mk := func(id string, mode string, bps int) Offer {
		return Offer{ID: id, PricingMode: mode, CostMultiplierBps: bps, CreatedAt: testAckAt}
	}
	offers := []Offer{
		mk("d30", PricingModeCostMultiplier, 7000),
		mk("d50", PricingModeCostMultiplier, 5000),
		mk("d95", PricingModeCostMultiplier, 500),
		mk("d80", PricingModeCostMultiplier, 2000),
	}
	sortOffersByPrice(offers, nil)
	var got []string
	for _, o := range offers {
		got = append(got, o.ID)
	}
	if want := []string{"d95", "d80", "d50", "d30"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", got, want)
	}
}
