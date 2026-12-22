package sellermarket

import (
	"context"
	"errors"
	"testing"
	"time"
)

// SPEC-056 R008 store: an import stops offers holding a listed key, a
// listed key cannot be listed or reactivated, and removal needs a reason.
func TestCredentialDenyListStore(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	mustCreate(t, s, testOffer("off_1", "acct_a", "fpleak"))
	mustCreate(t, s, testOffer("off_2", "acct_b", "fpok"))

	active := OfferStatusActive
	if n, err := s.ImportDenied(ctx, []string{"fpleak", "fp_unused"}, now); err != nil || n != 1 {
		t.Fatalf("import = %d %v", n, err)
	}
	if o, _ := s.GetOffer(ctx, "off_1"); o.Status != OfferStatusReported {
		t.Fatalf("listed key offer status = %s", o.Status)
	}
	if o, _ := s.GetOffer(ctx, "off_2"); o.Status != OfferStatusActive {
		t.Fatalf("other offer status = %s", o.Status)
	}
	if d, err := s.IsDenied(ctx, "fpleak"); err != nil || !d {
		t.Fatalf("IsDenied = %v %v", d, err)
	}
	// An older image (no R008) may set a reported offer back to active;
	// reloads still leave it out while the key is listed.
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET status = 'active' WHERE id = 'off_1'`); err != nil {
		t.Fatal(err)
	}
	if act, err := s.ListActiveOffers(ctx); err != nil || len(act) != 1 || act[0].ID != "off_2" {
		t.Fatalf("active offers with a listed key = %+v %v", act, err)
	}
	// A new image refuses to reactivate it from any status.
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET status = 'inactive' WHERE id = 'off_1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &active}); !errors.Is(err, ErrCredentialReported) {
		t.Fatalf("reactivate inactive offer with a listed key: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET status = ? WHERE id = 'off_1'`, OfferStatusReported); err != nil {
		t.Fatal(err)
	}
	// A second import of the same key stops nothing new.
	if n, err := s.ImportDenied(ctx, []string{"fpleak"}, now); err != nil || n != 0 {
		t.Fatalf("re-import = %d %v", n, err)
	}

	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &active}); !errors.Is(err, ErrCredentialReported) {
		t.Fatalf("reactivate listed offer: %v", err)
	}
	if err := s.DeleteOffer(ctx, "acct_a", "off_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateOffer(ctx, testOffer("off_3", "acct_a", "fpleak")); !errors.Is(err, ErrCredentialReported) {
		t.Fatalf("list a listed key: %v", err)
	}

	if err := s.RemoveDenied(ctx, "fpleak", " ", now); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("removal without reason: %v", err)
	}
	if err := s.RemoveDenied(ctx, "fpleak", "rotated by owner", now); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveDenied(ctx, "fpleak", "again", now); !errors.Is(err, ErrDenyEntryNotFound) {
		t.Fatalf("second removal: %v", err)
	}
	if d, _ := s.IsDenied(ctx, "fpleak"); d {
		t.Fatal("removed entry still denies")
	}
	stale := testOffer("off_5", "acct_b", "fpleak2")
	mustCreate(t, s, stale)
	if _, err := s.ImportDenied(ctx, []string{"fpleak2"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveDenied(ctx, "fpleak2", "cleared", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateOffer(ctx, testOffer("off_6", "acct_b", "fpleak2")); !errors.Is(err, ErrReportedOfferExists) {
		t.Fatalf("re-list over a stopped offer: %v", err)
	}
	mustCreate(t, s, testOffer("off_4", "acct_a", "fpleak"))
	// The insert binds every column right (the deny check adds a trailing
	// argument).
	want := testOffer("off_4", "acct_a", "fpleak")
	if got, err := s.GetOffer(ctx, "off_4"); err != nil || got.KeyFingerprint != "fpleak" || got.SellerAccountID != "acct_a" || got.Model != want.Model ||
		got.BaseURL != want.BaseURL || got.ProviderID != want.ProviderID || got.EncryptedKey != want.EncryptedKey || got.Status != OfferStatusActive || got.CapDailyCredits != want.CapDailyCredits {
		t.Fatalf("created offer = %+v %v", got, err)
	}
	list, err := s.ListDenied(ctx, 0)
	if err != nil || len(list) != 3 {
		t.Fatalf("deny list = %+v %v", list, err)
	}
	for _, d := range list {
		if d.KeyFingerprint == "fpleak" && (d.RemovedAt == "" || d.RemovedReason != "rotated by owner" || d.Source != DenySourceImport) {
			t.Fatalf("removed entry = %+v", d)
		}
	}
}

// R008 order book: Refresh and health write-backs never cache an active
// offer whose key is listed (an older image may have reactivated it).
func TestOrderBookSkipsDeniedKeys(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	mustCreate(t, s, testOffer("off_1", "acct_a", "fpleak"))
	if err := b.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 1 {
		t.Fatalf("before import = %v", got)
	}
	if _, err := s.ImportDenied(ctx, []string{"fpleak"}, clk.now()); err != nil {
		t.Fatal(err)
	}
	// The import route reloads the book.
	if err := b.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	// An older image sets the offer back to active.
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET status = 'active' WHERE id = 'off_1'`); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name string
		run  func() error
	}{
		{"success", func() error { return b.RecordSuccess(ctx, "off_1") }},
		{"failure", func() error { _, err := b.RecordFailure(ctx, "off_1", 500, "x"); return err }},
		{"success after failure", func() error { return b.RecordSuccess(ctx, "off_1") }},
		{"refresh", func() error { return b.Refresh(ctx, "off_1") }},
		{"reload", func() error { return b.Reload(ctx) }},
	}
	for _, st := range steps {
		name := st.name
		if err := st.run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 0 {
			t.Fatalf("after %s a listed key routes: %v", name, got)
		}
	}
}
