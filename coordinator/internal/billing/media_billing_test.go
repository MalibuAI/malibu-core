package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

var mediaTestNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func testMediaRateCard() config.MediaRateCard {
	return config.MediaRateCard{
		"img-model": {Kind: config.MediaKindImage, Images: []config.MediaImageRate{
			{Size: "1024x1024", Quality: "standard", CreditsPerImage: 40},
			{Size: "1024x1024", Quality: "hd", CreditsPerImage: 80},
		}},
		"vid-model": {Kind: config.MediaKindVideo, Videos: []config.MediaVideoRate{
			{Resolution: "1280x720", MaxDurationSeconds: 10, CreditsPerSecond: 12},
			{Resolution: "1280x720", MaxDurationSeconds: 60, CreditsPerSecond: 11},
		}},
	}
}

func openMediaTestStore(t *testing.T) *Store {
	t.Helper()
	store := openTestBillingStore(t)
	if err := testMediaRateCard().Validate(); err != nil {
		t.Fatalf("test media rate card: %v", err)
	}
	store.SetMediaRateCard(testMediaRateCard())
	return store
}

func admitImage(t *testing.T, store *Store, account, req string, n int64) MediaHold {
	t.Helper()
	h, err := store.AdmitMediaHold(context.Background(), MediaHoldAdmission{
		AccountID: account, RequestID: req, Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: n, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
	})
	if err != nil {
		t.Fatalf("AdmitMediaHold(%s): %v", req, err)
	}
	return h
}

func mustBalance(t *testing.T, store *Store, account string) PrepaidBalance {
	t.Helper()
	b, err := store.PrepaidBalanceFor(context.Background(), account)
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	return b
}

func TestMediaBillingPrepaidHoldPartialSuccessChargesDeliveredUnits(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-m", 500)

	var floorBefore int64
	_ = store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(contract), 0) FROM billing_compat_floor`).Scan(&floorBefore)
	if floorBefore >= billingCompatContractMediaBilling {
		t.Fatalf("compat floor %d before any media hold", floorBefore)
	}

	h := admitImage(t, store, "acct-m", "img-1", 4)
	if h.BoundCredits != 160 || h.UnitCredits != 40 || h.Funding != RoutedFundingPrepaid || h.Status != "active" {
		t.Fatalf("hold = %+v", h)
	}
	if b := mustBalance(t, store, "acct-m"); b.HeldCredits != 160 || b.Available() != 340 {
		t.Fatalf("balance after admit = %+v (available %d)", b, b.Available())
	}
	var floor int64
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractMediaBilling {
		t.Fatalf("compat floor after media hold = %d, %v", floor, err)
	}

	// Two of four images delivered; delivered count above the hold is clamped.
	c, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 2, Now: mediaTestNow})
	if err != nil {
		t.Fatalf("CloseMediaHold: %v", err)
	}
	if c.BilledUnits != 2 || c.GrossCredits != 80 || c.RefundedCredits != 80 || c.OperatorCredits != 80 || c.ProviderCredits != 0 {
		t.Fatalf("charge = %+v", c)
	}
	if b := mustBalance(t, store, "acct-m"); b.HeldCredits != 0 || b.SpentCredits != 80 || b.Available() != 420 {
		t.Fatalf("balance after close = %+v", b)
	}

	// Idempotent: the same close again returns the stored line item.
	again, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 2, Now: mediaTestNow})
	if err != nil || again != c {
		t.Fatalf("second close = %+v, %v; want %+v", again, err, c)
	}
	// Re-admitting a closed job is refused: a re-run must not reuse the
	// stored charge and deliver a second result free.
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-m", RequestID: "img-1", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 4, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
	}); !errors.Is(err, ErrMediaHoldSettled) {
		t.Fatalf("re-admit closed job: %v", err)
	}
	// A different outcome or unit count never looks like success.
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeFailed, Now: mediaTestNow}); !errors.Is(err, ErrMediaHoldSettled) {
		t.Fatalf("close with another outcome: %v", err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 3, Now: mediaTestNow}); !errors.Is(err, ErrMediaHoldSettled) {
		t.Fatalf("close with other units: %v", err)
	}
	if h.ReapAfter != mediaTestNow.Add(MediaHoldReapAge).Format(time.RFC3339Nano) || h.RateCardSHA256 != testMediaRateCard().Digest() || len(h.RateCardSHA256) != 64 {
		t.Fatalf("hold reap_after/digest = %q/%q", h.ReapAfter, h.RateCardSHA256)
	}

	h2 := admitImage(t, store, "acct-m", "img-2", 1)
	c2, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h2.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 99, Now: mediaTestNow})
	if err != nil || c2.BilledUnits != 1 || c2.GrossCredits != 40 {
		t.Fatalf("clamped close = %+v, %v", c2, err)
	}
}

func TestMediaBillingFailureCancelTimeoutRefundEverything(t *testing.T) {
	for _, outcome := range []string{MediaOutcomeFailed, MediaOutcomeCancelled, MediaOutcomeTimedOut} {
		t.Run(outcome, func(t *testing.T) {
			store := openMediaTestStore(t)
			seedPrepaidAccount(t, store, "acct-r", 200)
			h := admitImage(t, store, "acct-r", "img-r", 2)
			// Delivered units never bill on a non-succeeded outcome.
			c, err := store.CloseMediaHold(context.Background(), MediaCloseInput{HoldID: h.HoldID, Outcome: outcome, DeliveredUnits: 2, Now: mediaTestNow})
			if err != nil {
				t.Fatalf("CloseMediaHold: %v", err)
			}
			if c.GrossCredits != 0 || c.BilledUnits != 0 || c.RefundedCredits != 80 || c.Outcome != outcome {
				t.Fatalf("charge = %+v", c)
			}
			if b := mustBalance(t, store, "acct-r"); b.SpentCredits != 0 || b.HeldCredits != 0 || b.Available() != 200 {
				t.Fatalf("balance = %+v", b)
			}
		})
	}
}

func TestMediaBillingPromoSpentBeforeUSDC(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-p", 100)
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct-p", "admin_grant", 50, "media-promo-1", "{}", mediaTestNow)
		return err
	}); err != nil {
		t.Fatalf("grant promo: %v", err)
	}
	h := admitImage(t, store, "acct-p", "img-p", 2) // bound 80: 50 promo + 30 USDC
	b := mustBalance(t, store, "acct-p")
	if b.PromoHeld != 50 || b.HeldCredits != 30 || b.Available() != 70 {
		t.Fatalf("balance after admit = %+v", b)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 1, Now: mediaTestNow}); err != nil {
		t.Fatalf("close: %v", err)
	}
	b = mustBalance(t, store, "acct-p")
	if b.PromoSpent != 40 || b.SpentCredits != 0 || b.PromoHeld != 0 || b.HeldCredits != 0 || b.Available() != 110 {
		t.Fatalf("balance after close = %+v", b)
	}
}

func TestMediaBillingJointBalanceWithRoutedAndAllowance(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-j", 100)
	admitImage(t, store, "acct-j", "img-j1", 2) // holds 80
	_, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-j", RequestID: "img-j2", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
	})
	if !errors.Is(err, ErrMediaInsufficientPrepaid) {
		t.Fatalf("second hold past balance: %v", err)
	}
	// A routed hold sees the media hold too.
	_, err = store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-j", RequestID: "routed-j", Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 30_000, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: mediaTestNow,
	})
	if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("routed hold past joint balance: %v", err)
	}

	day := mediaTestNow.Format("2006-01-02")
	seedAllowanceGrant(t, store, "acct-a", day, 100)
	h, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-a", RequestID: "vid-a", Model: "vid-model", Kind: "video",
		Size: "1280x720", Units: 8, Now: mediaTestNow, // auto funding, 8s x 12 = 96
	})
	if err != nil || h.Funding != RoutedFundingAllowance || h.BoundCredits != 96 {
		t.Fatalf("allowance hold = %+v, %v", h, err)
	}
	granted, spent, held, err := allowanceBalance(ctx, store.db, "acct-a", day)
	if err != nil || granted != 100 || spent != 0 || held != 96 {
		t.Fatalf("allowance = %d/%d/%d, %v", granted, spent, held, err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 5, Now: mediaTestNow}); err != nil {
		t.Fatalf("close: %v", err)
	}
	_, spent, held, _ = allowanceBalance(ctx, store.db, "acct-a", day)
	if spent != 60 || held != 0 {
		t.Fatalf("allowance after close spent=%d held=%d", spent, held)
	}
}

func TestMediaBillingPricingAndAdmissionRefusals(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-x", 10_000)
	base := MediaHoldAdmission{AccountID: "acct-x", Model: "img-model", Kind: "image", Size: "1024x1024", Quality: "standard", Units: 1, Now: mediaTestNow}

	cases := []struct {
		name string
		mut  func(*MediaHoldAdmission)
		want error
	}{
		{"unknown model", func(a *MediaHoldAdmission) { a.Model = "nope" }, ErrMediaUnpriced},
		{"unknown quality", func(a *MediaHoldAdmission) { a.Quality = "ultra" }, ErrMediaUnpriced},
		{"kind mismatch", func(a *MediaHoldAdmission) { a.Kind = "video"; a.Quality = "" }, ErrMediaUnpriced},
		{"zero images", func(a *MediaHoldAdmission) { a.Units = 0 }, ErrMediaInvalid},
		{"too many images", func(a *MediaHoldAdmission) { a.Units = config.MaxMediaImagesPerRequest + 1 }, ErrMediaInvalid},
		{"video too long", func(a *MediaHoldAdmission) {
			a.Model, a.Kind, a.Size, a.Quality, a.Units = "vid-model", "video", "1280x720", "", 61
		}, ErrMediaUnpriced},
		{"video with quality", func(a *MediaHoldAdmission) { a.Model, a.Kind, a.Size, a.Units = "vid-model", "video", "1280x720", 5 }, ErrMediaInvalid},
		{"bad kind", func(a *MediaHoldAdmission) { a.Kind = "audio" }, ErrMediaInvalid},
		{"bad funding", func(a *MediaHoldAdmission) { a.Funding = "card" }, ErrMediaInvalid},
		{"bad key", func(a *MediaHoldAdmission) { a.KeyID = "bad key!" }, ErrMediaInvalid},
	}
	for i, tc := range cases {
		in := base
		in.RequestID = "refuse-" + string(rune('a'+i))
		tc.mut(&in)
		if _, err := store.AdmitMediaHold(ctx, in); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	// Video duration tiers: 10s uses the 10s tier, 11s the 60s tier.
	in := base
	in.RequestID, in.Model, in.Kind, in.Size, in.Quality, in.Units = "vid-10", "vid-model", "video", "1280x720", "", 10
	h, err := store.AdmitMediaHold(ctx, in)
	if err != nil || h.UnitCredits != 12 || h.TierMaxDurationSeconds != 10 || h.BoundCredits != 120 {
		t.Fatalf("10s hold = %+v, %v", h, err)
	}
	in.RequestID, in.Units = "vid-11", 11
	h, err = store.AdmitMediaHold(ctx, in)
	if err != nil || h.UnitCredits != 11 || h.TierMaxDurationSeconds != 60 || h.BoundCredits != 121 {
		t.Fatalf("11s hold = %+v, %v", h, err)
	}
	// A retried identical admission gets the same hold back, holding once.
	before := mustBalance(t, store, "acct-x")
	retry, err := store.AdmitMediaHold(ctx, in)
	if err != nil || retry.HoldID != h.HoldID || retry.BoundCredits != h.BoundCredits {
		t.Fatalf("retried admit = %+v, %v; want hold %s", retry, err, h.HoldID)
	}
	if after := mustBalance(t, store, "acct-x"); after != before {
		t.Fatalf("retry changed balance %+v -> %+v", before, after)
	}
	// A retry under another API key is refused, not a budget bypass.
	keyed := in
	keyed.KeyID = "key-other"
	if _, err := store.AdmitMediaHold(ctx, keyed); !errors.Is(err, ErrMediaHoldConflict) {
		t.Fatalf("retry under another key: %v", err)
	}
	// A retry still recovers the hold after the table stops pricing it.
	store.SetMediaRateCard(config.MediaRateCard{})
	if again, err := store.AdmitMediaHold(ctx, in); err != nil || again.HoldID != h.HoldID {
		t.Fatalf("retry after repricing = %+v, %v", again, err)
	}
	store.SetMediaRateCard(testMediaRateCard())
	// Reusing the id for anything else is refused.
	diff := in
	diff.Units = 12
	if _, err := store.AdmitMediaHold(ctx, diff); !errors.Is(err, ErrMediaHoldConflict) {
		t.Fatalf("request_id reused with other units: %v", err)
	}
	other := in
	other.AccountID = "acct-other"
	if _, err := store.AdmitMediaHold(ctx, other); !errors.Is(err, ErrMediaHoldConflict) {
		t.Fatalf("request_id reused by another account: %v", err)
	}
	// Unknown account billing mode.
	none := base
	none.AccountID, none.RequestID = "acct-none", "none-1"
	if _, err := store.AdmitMediaHold(ctx, none); !errors.Is(err, ErrMediaBillingUnsupported) {
		t.Fatalf("unknown account: %v", err)
	}
	// Prices frozen at admit: a new table does not reprice an open hold.
	store.SetMediaRateCard(config.MediaRateCard{"vid-model": {Kind: config.MediaKindVideo, Videos: []config.MediaVideoRate{{Resolution: "1280x720", MaxDurationSeconds: 60, CreditsPerSecond: 1000}}}})
	c, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 11, Now: mediaTestNow})
	if err != nil || c.GrossCredits != 121 {
		t.Fatalf("close after reprice = %+v, %v", c, err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: "mh_missing", Outcome: MediaOutcomeFailed}); !errors.Is(err, ErrMediaHoldNotFound) {
		t.Fatalf("missing hold: %v", err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: "done"}); !errors.Is(err, ErrMediaInvalid) {
		t.Fatalf("bad outcome: %v", err)
	}
}

func TestMediaBillingChargesAppendOnlyListAndReceipt(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-l", 1000)
	for i, req := range []string{"l-1", "l-2", "l-3"} {
		h := admitImage(t, store, "acct-l", req, 1)
		if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: int64(i % 2), Now: mediaTestNow}); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE media_billing_charges SET gross_credits = 0`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("update allowed: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM media_billing_charges`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("delete allowed: %v", err)
	}
	page, err := store.ListMediaCharges(ctx, "acct-l", 0, 2)
	if err != nil || len(page) != 2 || page[0].RequestID != "l-3" || page[1].RequestID != "l-2" {
		t.Fatalf("page 1 = %+v, %v", page, err)
	}
	page, err = store.ListMediaCharges(ctx, "acct-l", page[1].ChargeID, 2)
	if err != nil || len(page) != 1 || page[0].RequestID != "l-1" {
		t.Fatalf("page 2 = %+v, %v", page, err)
	}
	if other, err := store.ListMediaCharges(ctx, "acct-other", 0, 10); err != nil || len(other) != 0 {
		t.Fatalf("other account sees %d rows, %v", len(other), err)
	}

	view, status, err := store.LookupBuyerReceipt(ctx, "acct-l", "l-2", false)
	if err != nil || status != 200 || view.Attempts[0].SettlementSource != "gateway_metered" || view.Attempts[0].TerminalState != MediaOutcomeSucceeded {
		t.Fatalf("receipt = %+v, %d, %v", view, status, err)
	}
	if _, status, _ := store.LookupBuyerReceipt(ctx, "acct-other", "l-2", false); status != 403 {
		t.Fatalf("non-owner receipt status = %d", status)
	}
}

func TestMediaBillingReaperRefundsStaleHolds(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-s", 500)
	old := admitImage(t, store, "acct-s", "stale", 2)
	fresh, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-s", RequestID: "fresh", Model: "img-model", Kind: "image", Size: "1024x1024", Quality: "hd",
		Units: 1, Funding: RoutedFundingPrepaid, Now: mediaTestNow.Add(5 * time.Hour),
	})
	if err != nil {
		t.Fatalf("fresh admit: %v", err)
	}
	n, err := store.ReapStaleMediaHolds(ctx, 6*time.Hour, 10, mediaTestNow.Add(7*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("reaped %d, %v", n, err)
	}
	c, found, err := store.LookupMediaBillingCharge(ctx, old.RequestID)
	if err != nil || !found || c.Outcome != MediaOutcomeTimedOut || c.GrossCredits != 0 || c.RefundedCredits != 80 {
		t.Fatalf("reaped charge = %+v, %v, %v", c, found, err)
	}
	if b := mustBalance(t, store, "acct-s"); b.HeldCredits != fresh.BoundCredits || b.SpentCredits != 0 {
		t.Fatalf("balance = %+v", b)
	}
	// A late gateway close after the reaper refunded the job is refused, so
	// the gateway cannot mistake it for a billed success.
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: old.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 2, Now: mediaTestNow.Add(8 * time.Hour)}); !errors.Is(err, ErrMediaHoldSettled) {
		t.Fatalf("late close after reap: %v", err)
	}
}

func TestMediaBillingKeyBudgetRefusesAndCounts(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-k", 1000)
	budget := int64(100)
	if _, err := store.SetKeyBudget(ctx, "acct-k", "key-1", &budget, false, mediaTestNow); err != nil {
		t.Fatalf("SetKeyBudget: %v", err)
	}
	in := MediaHoldAdmission{AccountID: "acct-k", Model: "img-model", Kind: "image", Size: "1024x1024", Quality: "hd",
		Units: 2, Funding: RoutedFundingPrepaid, KeyID: "key-1", Now: mediaTestNow}
	in.RequestID = "k-over" // 160 > budget 100
	if _, err := store.AdmitMediaHold(ctx, in); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("over-budget admit: %v", err)
	}
	if b := mustBalance(t, store, "acct-k"); b.HeldCredits != 0 {
		t.Fatalf("refused admit left a hold: %+v", b)
	}
	keySpent := func() int64 {
		t.Helper()
		kb, err := store.KeyBudgets(ctx, "acct-k")
		if err != nil {
			t.Fatalf("KeyBudgets: %v", err)
		}
		for _, k := range kb {
			if k.KeyID == "key-1" {
				return k.SpentCredits
			}
		}
		t.Fatal("key-1 missing from KeyBudgets")
		return 0
	}
	in.RequestID, in.Units = "k-ok", 1 // 80
	h, err := store.AdmitMediaHold(ctx, in)
	if err != nil {
		t.Fatalf("in-budget admit: %v", err)
	}
	if got := keySpent(); got != 80 {
		t.Fatalf("open hold counts %d against the key, want 80", got)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeFailed, Now: mediaTestNow}); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := keySpent(); got != 0 {
		t.Fatalf("refunded job still counts %d against the key", got)
	}
	in.RequestID = "k-paid"
	h, err = store.AdmitMediaHold(ctx, in)
	if err != nil {
		t.Fatalf("second admit: %v", err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 1, Now: mediaTestNow}); err != nil {
		t.Fatalf("close succeeded: %v", err)
	}
	if got := keySpent(); got != 80 {
		t.Fatalf("succeeded job counts %d against the key, want 80", got)
	}
	// 80 spent + 80 more would pass the 100 budget.
	in.RequestID = "k-over-2"
	if _, err := store.AdmitMediaHold(ctx, in); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("admit past spent budget: %v", err)
	}
}

// A database created before media billing keeps its promo rows and gains the
// 'media' promo source on open, without recording the media compat floor.
func TestMediaBillingWidensLegacyPromoSourceCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	reqStore, err := requestlog.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	db := reqStore.DB()
	legacy := strings.ReplaceAll(promoCreditsSchema, promoSourceTypeCheckV2, promoSourceTypeCheckV1)
	if _, err := db.Exec(legacy); err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO promo_credit_holds (account_id, request_id, source_type, bound_credits, status, created_at_utc) VALUES ('a', 'r', 'routed', 5, 'active', 'x')`); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("NewStore on legacy db: %v", err)
	}
	for _, table := range []string{"promo_credit_holds", "promo_credit_charges"} {
		var ddl string
		if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ddl, promoSourceTypeCheckV2) || strings.Contains(ddl, promoSourceTypeCheckV1) {
			t.Fatalf("%s not widened: %s", table, ddl)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM promo_credit_holds WHERE source_type = 'routed'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("legacy promo row lost: %d, %v", n, err)
	}
	var floor int64
	_ = db.QueryRow(`SELECT COALESCE(MAX(contract), 0) FROM billing_compat_floor`).Scan(&floor)
	if floor >= billingCompatContractMediaBilling {
		t.Fatalf("widening alone recorded floor %d", floor)
	}
	// The widened CHECK accepts media rows on the pooled connections, and a
	// media promo split works end to end on the migrated database.
	if _, err := db.Exec(`INSERT INTO promo_credit_holds (account_id, request_id, source_type, bound_credits, status, created_at_utc) VALUES ('a', 'm', 'media', 1, 'charged', 'x')`); err != nil {
		t.Fatalf("media promo row refused after widening: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO promo_credit_holds (account_id, request_id, source_type, bound_credits, status, created_at_utc) VALUES ('a', 'n', 'video', 1, 'charged', 'x')`); err == nil {
		t.Fatal("unknown source_type accepted after widening")
	}
	store.SetMediaRateCard(testMediaRateCard())
	seedPrepaidAccount(t, store, "acct-legacy", 100)
	if err := store.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(context.Background(), conn, "acct-legacy", "admin_grant", 50, "legacy-promo", "{}", mediaTestNow)
		return err
	}); err != nil {
		t.Fatalf("grant promo: %v", err)
	}
	h := admitImage(t, store, "acct-legacy", "legacy-img", 2)
	if _, err := store.CloseMediaHold(context.Background(), MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 2, Now: mediaTestNow}); err != nil {
		t.Fatalf("close on migrated db: %v", err)
	}
	if b := mustBalance(t, store, "acct-legacy"); b.PromoSpent != 50 || b.SpentCredits != 30 {
		t.Fatalf("migrated db balance = %+v", b)
	}
}

// A keyed allowance-funded hold (no prepaid key attribution row) can still be
// recovered by an identical retry, and not under another key.
func TestMediaBillingKeyedAllowanceRetry(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	day := mediaTestNow.Format("2006-01-02")
	seedAllowanceGrant(t, store, "acct-ka", day, 1_000)
	in := MediaHoldAdmission{AccountID: "acct-ka", RequestID: "ka-1", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 2, KeyID: "key-1", Now: mediaTestNow}
	h, err := store.AdmitMediaHold(ctx, in)
	if err != nil || h.Funding != RoutedFundingAllowance || h.KeyID != "key-1" {
		t.Fatalf("admit = %+v, %v", h, err)
	}
	if again, err := store.AdmitMediaHold(ctx, in); err != nil || again.HoldID != h.HoldID {
		t.Fatalf("keyed allowance retry = %+v, %v", again, err)
	}
	for _, k := range []string{"", "key-2"} {
		other := in
		other.KeyID = k
		if _, err := store.AdmitMediaHold(ctx, other); !errors.Is(err, ErrMediaHoldConflict) {
			t.Fatalf("retry under key %q: %v", k, err)
		}
	}
}

// Parallel admissions for one account never hold more than its balance,
// across the media, routed and fleet lanes (BEGIN IMMEDIATE serializes the
// joint balance read and the insert).
func TestMediaBillingConcurrentAdmissionsNeverOverHold(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-c", 1_000) // room for 6 holds of 160
	const workers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
				AccountID: "acct-c", RequestID: fmt.Sprintf("par-%d", i), Model: "img-model", Kind: "image",
				Size: "1024x1024", Quality: "standard", Units: 4, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
			})
			switch {
			case err == nil:
				mu.Lock()
				admitted++
				mu.Unlock()
			case !errors.Is(err, ErrMediaInsufficientPrepaid):
				t.Errorf("admit %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	if admitted != 6 {
		t.Fatalf("admitted %d holds of 160 on 1000 credits, want 6", admitted)
	}
	if b := mustBalance(t, store, "acct-c"); b.HeldCredits != 960 || b.Available() < 0 {
		t.Fatalf("balance after parallel admits = %+v", b)
	}
}

// Racing closes (gateway retries and the reaper) leave exactly one charge;
// every loser gets the stored line item or ErrMediaHoldSettled.
func TestMediaBillingConcurrentClosesChargeOnce(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-cc", 500)
	h := admitImage(t, store, "acct-cc", "cc-1", 4)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			switch i % 3 {
			case 0:
				_, err = store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 3, Now: mediaTestNow})
			case 1:
				_, err = store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeFailed, Now: mediaTestNow})
			default:
				_, err = store.ReapStaleMediaHolds(ctx, time.Hour, 10, mediaTestNow.Add(8*time.Hour))
			}
			if err != nil && !errors.Is(err, ErrMediaHoldSettled) {
				t.Errorf("close %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	var n int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_billing_charges WHERE hold_id = ?`, h.HoldID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("charges for hold = %d, %v; want 1", n, err)
	}
	if b := mustBalance(t, store, "acct-cc"); b.HeldCredits != 0 {
		t.Fatalf("held after racing closes = %+v", b)
	}
}

// A media admission may not reuse a routed request id.
func TestMediaBillingRefusesRoutedRequestID(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-rr", 50_000)
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-rr", RequestID: "shared-1", Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 1_000, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: mediaTestNow,
	}); err != nil {
		t.Fatalf("routed admit: %v", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{AccountID: "acct-rr", RequestID: "shared-1", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingPrepaid, Now: mediaTestNow}); !errors.Is(err, ErrMediaHoldConflict) {
		t.Fatalf("media admit on routed request id: %v", err)
	}
	// And the reverse: a routed admit may not reuse a media request id.
	admitImage(t, store, "acct-rr", "media-1", 1)
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-rr", RequestID: "media-1", Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 1_000, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: mediaTestNow,
	}); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("routed admit on media request id: %v", err)
	}
	if _, err := store.ListMediaCharges(ctx, "acct-rr", 0, MaxMediaChargePage+2); !errors.Is(err, ErrMediaInvalid) {
		t.Fatalf("oversized list limit: %v", err)
	}
}

func TestMediaBillingCryptoOnlyEnforcementAndHeadroom(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	card := testMediaRateCard()
	card["img-crypto"] = config.MediaRateCardEntry{
		Kind:       config.MediaKindImage,
		CryptoOnly: true,
		Images:     []config.MediaImageRate{{Size: "1024x1024", Quality: "standard", CreditsPerImage: 100}},
	}
	if err := card.Validate(); err != nil {
		t.Fatalf("validate crypto card: %v", err)
	}
	store.SetMediaRateCard(card)

	day := mediaTestNow.Format("2006-01-02")

	// 1. Daily allowance account must be rejected (both explicit allowance and auto).
	seedAllowanceGrant(t, store, "acct-allow", day, 1_000)
	for _, funding := range []string{RoutedFundingAllowance, RoutedFundingAuto} {
		_, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
			AccountID: "acct-allow", RequestID: "c-allow-" + funding, Model: "img-crypto", Kind: "image",
			Size: "1024x1024", Quality: "standard", Units: 1, Funding: funding, Now: mediaTestNow,
		})
		if !errors.Is(err, ErrMediaCryptoFundingRequired) {
			t.Fatalf("allowance (%s) on crypto_only: err = %v, want ErrMediaCryptoFundingRequired", funding, err)
		}
	}

	// 2. Promo-only account must be rejected.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct-promo", "admin_grant", 1_000, "c-promo-1", "{}", mediaTestNow)
		return err
	}); err != nil {
		t.Fatalf("grant promo: %v", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-promo", RequestID: "c-promo", Model: "img-crypto", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
	}); !errors.Is(err, ErrMediaCryptoFundingRequired) {
		t.Fatalf("promo-only on crypto_only: err = %v, want ErrMediaCryptoFundingRequired", err)
	}

	// 3. Stripe-only account must be rejected.
	if _, err := store.BindStripeCustomer(ctx, "acct-stripe", "cus_only", mediaTestNow); err != nil {
		t.Fatalf("BindStripeCustomer: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_stripe_only", EventType: "checkout.session.completed", PaymentIntentID: "pi_only",
		AccountID: "acct-stripe", StripeCustomerID: "cus_only", AmountCredits: 5_000,
	}, mediaTestNow); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-stripe", RequestID: "c-stripe", Model: "img-crypto", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, Now: mediaTestNow,
	}); !errors.Is(err, ErrMediaCryptoFundingRequired) {
		t.Fatalf("stripe-only on crypto_only: err = %v, want ErrMediaCryptoFundingRequired", err)
	}

	// 4. Mixed account ($5000 Stripe + $250 Crypto + $500 Promo):
	// Only up to $250 may be held/charged on crypto_only; promo & Stripe are untouched.
	seedPrepaidAccount(t, store, "acct-mixed", 250)
	if _, err := store.BindStripeCustomer(ctx, "acct-mixed", "cus_mixed", mediaTestNow); err != nil {
		t.Fatalf("BindStripeCustomer mixed: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_mixed", EventType: "checkout.session.completed", PaymentIntentID: "pi_mixed",
		AccountID: "acct-mixed", StripeCustomerID: "cus_mixed", AmountCredits: 5_000,
	}, mediaTestNow); err != nil {
		t.Fatalf("CreditStripeDeposit mixed: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct-mixed", "admin_grant", 500, "c-mixed-promo-1", "{}", mediaTestNow)
		return err
	}); err != nil {
		t.Fatalf("grant promo mixed: %v", err)
	}

	// Two 100-credit holds consume 200 of 250 crypto headroom; a third 100-credit hold fails cleanly.
	h1, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-mixed", RequestID: "c-m1", Model: "img-crypto", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, Now: mediaTestNow,
	})
	if err != nil || !h1.CryptoOnly || h1.Funding != RoutedFundingPrepaid {
		t.Fatalf("mixed hold 1 = %+v, %v", h1, err)
	}
	h2, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-mixed", RequestID: "c-m2", Model: "img-crypto", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, Now: mediaTestNow,
	})
	if err != nil {
		t.Fatalf("mixed hold 2 = %v", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-mixed", RequestID: "c-m3", Model: "img-crypto", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, Now: mediaTestNow,
	}); !errors.Is(err, ErrMediaCryptoFundingRequired) {
		t.Fatalf("concurrent hold over crypto headroom: err = %v, want ErrMediaCryptoFundingRequired", err)
	}

	// Settle h1 succeeded (100 debited from crypto headroom), fail h2 (0 debited).
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h1.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 1, Now: mediaTestNow}); err != nil {
		t.Fatalf("close h1: %v", err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h2.HoldID, Outcome: MediaOutcomeFailed, Now: mediaTestNow}); err != nil {
		t.Fatalf("close h2: %v", err)
	}
	var headroom int64
	if err := store.db.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = 'acct-mixed'`).Scan(&headroom); err != nil {
		t.Fatalf("read crypto headroom: %v", err)
	}
	if headroom != 150 {
		t.Fatalf("crypto headroom after 100 charge + 100 refund = %d, want 150", headroom)
	}
	// Promo credits remained 100% untouched.
	if b := mustBalance(t, store, "acct-mixed"); b.PromoAvailable() != 500 || b.PromoSpent != 0 {
		t.Fatalf("promo balance modified by crypto_only: %+v", b)
	}

	// Compat floor raised to 10 on crypto_only hold.
	var floor int64
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractCryptoOnlyMedia {
		t.Fatalf("compat floor after crypto_only hold = %d, %v; want %d", floor, err, billingCompatContractCryptoOnlyMedia)
	}
}

func TestMediaBillingCryptoOnlyHeadroomPreservedUnderConcurrentNonCryptoSettle(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	card := testMediaRateCard()
	card["img-crypto"] = config.MediaRateCardEntry{
		Kind:       config.MediaKindImage,
		CryptoOnly: true,
		Restricted: true,
		Images:     []config.MediaImageRate{{Size: "1024x1024", Quality: "standard", CreditsPerImage: 100}},
	}
	store.SetMediaRateCard(card)

	// Account has $100 crypto + $150 Stripe = $250 total USDC.
	seedPrepaidAccount(t, store, "acct-race", 100)
	if _, err := store.BindStripeCustomer(ctx, "acct-race", "cus_race", mediaTestNow); err != nil {
		t.Fatalf("BindStripeCustomer: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_race", EventType: "checkout.session.completed", PaymentIntentID: "pi_race",
		AccountID: "acct-race", StripeCustomerID: "cus_race", AmountCredits: 150,
	}, mediaTestNow); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}

	// 1. Open a Stripe-backed normal routed hold ($100) first; it must NOT block admitting a $100 crypto_only hold.
	rh, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-race", RequestID: "routed-first", Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 100_000, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: mediaTestNow,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	mh, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-race", RequestID: "crypto-img-1", Model: "img-crypto", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, Now: mediaTestNow,
	})
	if err != nil {
		t.Fatalf("crypto_only admit while Stripe-backed hold open: %v", err)
	}

	// 2. Settle the non-crypto routed hold BEFORE the crypto_only hold closes; crypto headroom must remain reserved ($100).
	rc, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: rh.HoldID, PromptTokens: 100_000, SettleReason: "ok", Now: mediaTestNow,
	})
	if err != nil || rc.GrossCredits != 100 {
		t.Fatalf("CloseRoutedHold = %+v, %v", rc, err)
	}
	var headroomAfterRouted int64
	if err := store.db.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = 'acct-race'`).Scan(&headroomAfterRouted); err != nil {
		t.Fatalf("read headroom: %v", err)
	}
	if headroomAfterRouted != 100 {
		t.Fatalf("non-crypto settle drained active crypto_only headroom: remaining=%d, want 100", headroomAfterRouted)
	}

	// 3. Now close crypto_only hold succeeded: it consumes the $100 crypto headroom cleanly.
	mc, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: mh.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 1, Now: mediaTestNow})
	if err != nil || mc.GrossCredits != 100 {
		t.Fatalf("CloseMediaHold = %+v, %v", mc, err)
	}
	var headroomFinal int64
	if err := store.db.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = 'acct-race'`).Scan(&headroomFinal); err != nil {
		t.Fatalf("read final headroom: %v", err)
	}
	if headroomFinal != 0 {
		t.Fatalf("final headroom = %d, want 0", headroomFinal)
	}

	// 4. Historical Stripe account with $50 Stripe spent + $10 remaining crypto asking for $100 gets ErrMediaInsufficientPrepaid (not crypto_funding_required).
	seedPrepaidAccount(t, store, "acct-hist", 10)
	if _, err := store.BindStripeCustomer(ctx, "acct-hist", "cus_hist", mediaTestNow); err != nil {
		t.Fatalf("BindStripeCustomer hist: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_hist", EventType: "checkout.session.completed", PaymentIntentID: "pi_hist",
		AccountID: "acct-hist", StripeCustomerID: "cus_hist", AmountCredits: 50,
	}, mediaTestNow); err != nil {
		t.Fatalf("CreditStripeDeposit hist: %v", err)
	}
	// Spend the $50 Stripe via non-crypto media hold (which leaves remaining_credits=10, USDCAvailable=10).
	normHold, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-hist", RequestID: "hist-spend", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingPrepaid, Now: mediaTestNow, // 40 credits
	})
	if err != nil {
		t.Fatalf("hist normal admit: %v", err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: normHold.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 1, Now: mediaTestNow}); err != nil {
		t.Fatalf("hist normal close: %v", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-hist", RequestID: "hist-crypto", Model: "img-crypto", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
	}); !errors.Is(err, ErrMediaInsufficientPrepaid) {
		t.Fatalf("low balance on historical stripe account = %v, want ErrMediaInsufficientPrepaid", err)
	}
}

func TestMediaBillingResellerIsolation(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	now := mediaTestNow
	day := now.Format("2006-01-02")

	// Non-crypto_only model ("img-model", 40 credits/image) MUST still enforce
	// full crypto-only USDC + key-attribution reseller isolation.
	promoReseller := "acct-reseller-media-promo"
	if _, err := store.UpsertResellerAccount(ctx, ResellerAccountInput{AccountID: promoReseller, Note: "promo media test"}, now); err != nil {
		t.Fatalf("UpsertResellerAccount promo: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, promoReseller, "admin_grant", 5_000, "rm-promo-1", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grant promo: %v", err)
	}
	seedAllowanceGrant(t, store, promoReseller, day, 5_000)

	// Unattributed call (empty KeyID) fails closed with ErrChildKeyForbidden.
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: promoReseller, RequestID: "rm-unattrib", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, KeyID: "", Now: now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("unattributed reseller media hold = %v, want ErrChildKeyForbidden", err)
	}

	// Attributed reseller call with ONLY promo + stake allowance (zero crypto USDC)
	// must be rejected (fails on pre-fix path where non-crypto_only spent promo/allowance).
	for _, funding := range []string{RoutedFundingAuto, RoutedFundingPrepaid, RoutedFundingAllowance} {
		if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
			AccountID: promoReseller, RequestID: "rm-promo-" + funding, Model: "img-model", Kind: "image",
			Size: "1024x1024", Quality: "standard", Units: 1, Funding: funding, KeyID: "key_child_rm1", Now: now,
		}); !errors.Is(err, ErrMediaCryptoFundingRequired) {
			t.Fatalf("promo-only reseller (%s) = %v, want ErrMediaCryptoFundingRequired", funding, err)
		}
	}

	// Confirm no media hold or promo hold was persisted.
	var holdCount, promoHoldCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_holds WHERE account_id = ?`, promoReseller).Scan(&holdCount); err != nil || holdCount != 0 {
		t.Fatalf("expected 0 media_holds for rejected reseller, got %d (err=%v)", holdCount, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_credit_holds WHERE account_id = ?`, promoReseller).Scan(&promoHoldCount); err != nil || promoHoldCount != 0 {
		t.Fatalf("expected 0 promo_credit_holds for rejected reseller, got %d (err=%v)", promoHoldCount, err)
	}

	// Orphan account with an is_reseller_child=1 key (no reseller_accounts row) fails closed.
	orphanAcct := "acct-orphan-media-child"
	orphanBudget := int64(5_000)
	if _, _, err := store.UpdateKeyBudget(ctx, orphanAcct, "key_orphan_m1", KeyBudgetUpdate{
		SetBudgetCredits:   true,
		BudgetCredits:      &orphanBudget,
		SetIsResellerChild: true,
		IsResellerChild:    true,
	}, nil, now); err != nil {
		t.Fatalf("seed orphan child key: %v", err)
	}
	seedPrepaidAccount(t, store, orphanAcct, 5_000)
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: orphanAcct, RequestID: "rm-orphan-unattrib", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, KeyID: "", Now: now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("orphan unattributed media hold = %v, want ErrChildKeyForbidden", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: orphanAcct, RequestID: "rm-orphan-keyed", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, KeyID: "key_orphan_m1", Now: now,
	}); !errors.Is(err, ErrResellerNotApproved) {
		t.Fatalf("orphan keyed media hold = %v, want ErrResellerNotApproved", err)
	}

	// Active reseller with crypto USDC + Stripe + promo credits:
	// succeeds ONLY against crypto USDC, sets crypto_only=1, leaves promo untouched,
	// and refuses to overflow into Stripe credits.
	mixedReseller := "acct-reseller-media-mixed"
	if _, err := store.UpsertResellerAccount(ctx, ResellerAccountInput{AccountID: mixedReseller, Note: "mixed media test"}, now); err != nil {
		t.Fatalf("UpsertResellerAccount mixed: %v", err)
	}
	seedPrepaidAccount(t, store, mixedReseller, 50) // 50 credits of crypto deposit
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET paid_credits = paid_credits + 5000 WHERE account_id = ?`, mixedReseller); err != nil {
		t.Fatalf("seed non-crypto balance: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, mixedReseller, "admin_grant", 500, "rm-mixed-promo", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grant mixed promo: %v", err)
	}
	childBudget := int64(5_000)
	if _, _, err := store.UpdateKeyBudget(ctx, mixedReseller, "key_child_rm_ok", KeyBudgetUpdate{
		SetBudgetCredits:   true,
		BudgetCredits:      &childBudget,
		SetIsResellerChild: true,
		IsResellerChild:    true,
	}, nil, now); err != nil {
		t.Fatalf("seed child key: %v", err)
	}

	// Explicit allowance must fail closed.
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: mixedReseller, RequestID: "rm-mixed-allow", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAllowance, KeyID: "key_child_rm_ok", Now: now,
	}); !errors.Is(err, ErrMediaCryptoFundingRequired) {
		t.Fatalf("mixed reseller explicit allowance = %v, want ErrMediaCryptoFundingRequired", err)
	}

	// First 40-credit hold succeeds from 50 crypto headroom with crypto_only=1 and no promo hold.
	h, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: mixedReseller, RequestID: "rm-mixed-ok", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, KeyID: "key_child_rm_ok", Now: now,
	})
	if err != nil {
		t.Fatalf("mixed reseller crypto hold failed: %v", err)
	}
	if !h.CryptoOnly || h.Funding != RoutedFundingPrepaid || h.KeyID != "key_child_rm_ok" {
		t.Fatalf("unexpected reseller media hold invariants: %+v", h)
	}
	var dbCryptoOnly int
	if err := store.db.QueryRowContext(ctx, `SELECT crypto_only FROM media_holds WHERE hold_id = ?`, h.HoldID).Scan(&dbCryptoOnly); err != nil || dbCryptoOnly != 1 {
		t.Fatalf("persisted media_holds.crypto_only = %d (err=%v), want 1", dbCryptoOnly, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_credit_holds WHERE account_id = ?`, mixedReseller).Scan(&promoHoldCount); err != nil || promoHoldCount != 0 {
		t.Fatalf("expected 0 promo_credit_holds for active reseller hold, got %d (err=%v)", promoHoldCount, err)
	}

	// Second 40-credit hold must be refused (only 10 crypto headroom left, even with 5000 non-crypto + 500 promo).
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: mixedReseller, RequestID: "rm-mixed-overflow", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, KeyID: "key_child_rm_ok", Now: now,
	}); !errors.Is(err, ErrMediaCryptoFundingRequired) {
		t.Fatalf("reseller overflow into non-crypto/promo = %v, want ErrMediaCryptoFundingRequired", err)
	}

	// Settle succeeded: promo untouched, crypto headroom drops from 50 to 10.
	mc, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 1, Now: now})
	if err != nil || mc.GrossCredits != 40 {
		t.Fatalf("CloseMediaHold reseller = %+v, %v", mc, err)
	}
	var headroom int64
	if err := store.db.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, mixedReseller).Scan(&headroom); err != nil || headroom != 10 {
		t.Fatalf("crypto headroom after settle = %d (err=%v), want 10", headroom, err)
	}
	if b := mustBalance(t, store, mixedReseller); b.PromoAvailable() != 500 || b.PromoSpent != 0 {
		t.Fatalf("promo balance touched by reseller media settle: %+v", b)
	}
	var keySpent int64
	if err := store.db.QueryRowContext(ctx, `SELECT spent_credits FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`, mixedReseller, "key_child_rm_ok").Scan(&keySpent); err != nil || keySpent != 40 {
		t.Fatalf("child key spent_credits after media settle = %d (err=%v), want 40", keySpent, err)
	}

	// Suspended reseller is rejected with ErrResellerNotApproved even with remaining crypto headroom.
	if _, err := store.SetResellerAccountStatus(ctx, mixedReseller, ResellerStatusSuspended, "audit suspend", now); err != nil {
		t.Fatalf("suspend reseller: %v", err)
	}
	if _, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer: "0xrm2", Nonce: "0xnonce-rm-2", AccountID: mixedReseller, PayTo: "0xto",
		AmountCredits: 100, FromBlock: 1, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment suspended: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xrm2", "0xnonce-rm-2", "0xtxrm2", now); err != nil {
		t.Fatalf("CreditPrepaidPayment suspended: %v", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: mixedReseller, RequestID: "rm-mixed-suspended", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingAuto, KeyID: "key_child_rm_ok", Now: now,
	}); !errors.Is(err, ErrResellerNotApproved) {
		t.Fatalf("suspended reseller media hold = %v, want ErrResellerNotApproved", err)
	}

	// Compat floor raised to at least billingCompatContractCryptoOnlyMedia.
	var floor int64
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor < billingCompatContractCryptoOnlyMedia {
		t.Fatalf("compat floor after reseller media hold = %d (err=%v), want >= %d", floor, err, billingCompatContractCryptoOnlyMedia)
	}
}
