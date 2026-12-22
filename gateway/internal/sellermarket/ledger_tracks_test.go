package sellermarket

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeAccounts struct {
	mu   sync.Mutex
	rows []LedgerAccount
	fail bool
}

func (f *fakeAccounts) Accounts(context.Context) ([]LedgerAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, unavailable()
	}
	return append([]LedgerAccount(nil), f.rows...), nil
}

func (f *fakeAccounts) set(fail bool, rows ...LedgerAccount) {
	f.mu.Lock()
	f.rows, f.fail = rows, fail
	f.mu.Unlock()
}

func lvl(s string) *string { return &s }

func partner(id string) LedgerAccount {
	return LedgerAccount{SellerAccountID: id, Track: SellerTrackPartner}
}

func openAt(id, level string) LedgerAccount {
	return LedgerAccount{SellerAccountID: id, Track: SellerTrackOpen, TrustLevel: lvl(level)}
}

func testCeiling(level string) int64 {
	switch level {
	case SellerLevelEstablished:
		return 3 * CreditsPerUSD
	case SellerLevelTrusted:
		return 0
	}
	return CreditsPerUSD
}

// SPEC-056-R007: while self-serve is closed only the ledger partner track
// routes; a failed accounts read keeps the last snapshot and never admits a
// seller it did not cover.
func TestOrderBookLedgerTracksFailClosed(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	src := &fakeAccounts{}
	b.SetAccountPolicy(AccountPolicy{Source: src, Ceiling: testCeiling})
	mustCreate(t, s, testOffer("off_p", "acct_p", "fp1"))
	mustCreate(t, s, testOffer("off_o", "acct_o", "fp2"))

	src.set(true)
	_ = b.Reload(ctx)
	if got := b.SelectOffers([]string{"gpt-5.1"}, ""); len(got) != 0 {
		t.Fatalf("no accounts read yet, selection = %v", ids(got))
	}

	src.set(false, partner("acct_p"))
	_ = b.Reload(ctx)
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 1 || got[0] != "off_p" {
		t.Fatalf("closed self-serve selection = %v", got)
	}
	if a, ok := b.Account("acct_o"); !ok || a.Track != SellerTrackOpen || a.Level() != SellerLevelNew {
		t.Fatalf("unlisted seller with offers = %+v %v", a, ok)
	}
	if _, ok := b.Account("acct_nobody"); ok {
		t.Fatal("a seller with no offers and no ledger row must be unknown")
	}

	// Self-serve open: both route. A later failed read keeps the snapshot,
	// but a seller that appeared after it stays out.
	b.SetAccountPolicy(AccountPolicy{Source: src, SelfServe: true, Ceiling: testCeiling})
	_ = b.Reload(ctx)
	if got := b.SelectOffers([]string{"gpt-5.1"}, ""); len(got) != 2 {
		t.Fatalf("open self-serve selection = %v", ids(got))
	}
	mustCreate(t, s, testOffer("off_late", "acct_late", "fp3"))
	src.set(true)
	_ = b.Reload(ctx)
	got := ids(b.SelectOffers([]string{"gpt-5.1"}, ""))
	if len(got) != 2 || strings.Contains(strings.Join(got, ","), "off_late") {
		t.Fatalf("after failed read selection = %v", got)
	}
	if _, ok := b.AcquireSlot("off_late"); ok {
		t.Fatal("uncovered seller acquired a slot")
	}
	if b.Stats().AccountsErrors != 2 {
		t.Fatalf("accounts errors = %d", b.Stats().AccountsErrors)
	}
}

// SPEC-056-R004: at equal cost, partner first, then higher trust level.
func TestOrderBookTieBreakByTrackAndLevel(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	src := &fakeAccounts{}
	src.set(false, openAt("acct_new", SellerLevelNew), openAt("acct_est", SellerLevelEstablished), openAt("acct_tr", SellerLevelTrusted), partner("acct_p"))
	b.SetAccountPolicy(AccountPolicy{Source: src, SelfServe: true, Ceiling: testCeiling})
	for i, sa := range []string{"acct_new", "acct_est", "acct_tr", "acct_p"} {
		mustCreate(t, s, testOffer("off_"+sa, sa, "fp"+string(rune('a'+i))))
	}
	_ = b.Reload(ctx)
	want := "off_acct_p,off_acct_tr,off_acct_est,off_acct_new"
	if got := strings.Join(ids(b.SelectOffers([]string{"gpt-5.1"}, "")), ","); got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
}

// SPEC-056-R007: the level ceiling counts buyer spend per credential group
// across models, survives delete and re-list, and never applies to partners.
func TestOrderBookLevelCeilingPerCredentialGroup(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	src := &fakeAccounts{}
	src.set(false, openAt("acct_o", SellerLevelNew), partner("acct_p"))
	b.SetAccountPolicy(AccountPolicy{Source: src, SelfServe: true, Ceiling: testCeiling})
	mustCreate(t, s, testOffer("off_a", "acct_o", "fpo"))
	mini := testOffer("off_b", "acct_o", "fpo")
	mini.Model = "gpt-5.1-mini"
	mustCreate(t, s, mini)
	mustCreate(t, s, testOffer("off_p", "acct_p", "fpp"))
	_ = b.Reload(ctx)
	if got := b.CeilingCredits("acct_o"); got != CreditsPerUSD {
		t.Fatalf("ceiling = %d", got)
	}
	if got := b.CeilingCredits("acct_p"); got != 0 {
		t.Fatalf("partner ceiling = %d", got)
	}

	if err := b.RecordSpend(ctx, "off_a", CreditsPerUSD-1); err != nil {
		t.Fatal(err)
	}
	if got := b.SelectOffers([]string{"gpt-5.1-mini"}, ""); len(got) != 1 {
		t.Fatalf("under ceiling, mini selection = %v", ids(got))
	}
	if err := b.RecordSpend(ctx, "off_b", 1); err != nil {
		t.Fatal(err)
	}
	if got := b.SelectOffers([]string{"gpt-5.1-mini"}, ""); len(got) != 0 {
		t.Fatalf("group at ceiling, mini selection = %v", ids(got))
	}
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 1 || got[0] != "off_p" {
		t.Fatalf("group at ceiling, selection = %v", got)
	}
	if err := b.RecordSpend(ctx, "off_p", 10*CreditsPerUSD); err != nil {
		t.Fatal(err)
	}
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 1 || got[0] != "off_p" {
		t.Fatalf("partner must ignore the level ceiling: %v", got)
	}

	// Delete and re-list the same key: the group spend survives a reload.
	if err := s.DeleteOffer(ctx, "acct_o", "off_a"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, testOffer("off_a2", "acct_o", "fpo"))
	_ = b.Reload(ctx)
	for _, o := range b.SelectOffers([]string{"gpt-5.1"}, "") {
		if o.SellerAccountID == "acct_o" {
			t.Fatalf("re-listed key escaped the ceiling: %s", o.ID)
		}
	}

	// Promotion to trusted (no ceiling) re-admits it.
	src.set(false, openAt("acct_o", SellerLevelTrusted), partner("acct_p"))
	_ = b.Reload(ctx)
	if got := b.SelectOffers([]string{"gpt-5.1-mini"}, ""); len(got) != 1 {
		t.Fatalf("trusted mini selection = %v", ids(got))
	}
}

func TestCheckSelfServeGate(t *testing.T) {
	ctx := context.Background()
	ok := LedgerConfig{HoldHours: LedgerLevelValues{New: 72, Established: 24}}
	if err := CheckSelfServe(ctx, cfgSrc{cfg: ok}, 25, 150); err != nil {
		t.Fatalf("valid gate: %v", err)
	}
	for name, c := range map[string]struct {
		src      ConfigSource
		new, est float64
	}{
		"no ledger":        {nil, 25, 150},
		"unreadable":       {cfgSrc{err: unavailable()}, 25, 150},
		"zero new hold":    {cfgSrc{cfg: LedgerConfig{HoldHours: LedgerLevelValues{Established: 24}}}, 25, 150},
		"zero est hold":    {cfgSrc{cfg: LedgerConfig{HoldHours: LedgerLevelValues{New: 72}}}, 25, 150},
		"zero new ceiling": {cfgSrc{cfg: ok}, 0, 150},
		"zero est ceiling": {cfgSrc{cfg: ok}, 25, 0},
		"negative ceiling": {cfgSrc{cfg: ok}, -1, 150},
	} {
		if err := CheckSelfServe(ctx, c.src, c.new, c.est); err == nil {
			t.Fatalf("%s: gate passed", name)
		}
	}
}

type cfgSrc struct {
	cfg LedgerConfig
	err error
}

func (c cfgSrc) Config(context.Context) (LedgerConfig, error) { return c.cfg, c.err }

// Audit fixes: spend from a request whose offer was deleted while it ran
// still counts for the credential group; ceiling-bound groups cap in-flight
// work across their offers; the group table never bumps user_version.
func TestOrderBookGroupSpendSurvivesDeleteInFlightAndBoundsConcurrency(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	src := &fakeAccounts{}
	src.set(false, openAt("acct_o", SellerLevelNew))
	b.SetAccountPolicy(AccountPolicy{Source: src, SelfServe: true, Ceiling: testCeiling})
	o := testOffer("off_a", "acct_o", "fpo")
	o.ConcurrencyCap = 100
	mustCreate(t, s, o)
	mini := testOffer("off_b", "acct_o", "fpo")
	mini.Model, mini.ConcurrencyCap = "gpt-5.1-mini", 100
	mustCreate(t, s, mini)
	_ = b.Reload(ctx)

	var leases []Lease
	for i := 0; i < defaultCappedConcurrency; i++ {
		id := "off_a"
		if i%2 == 1 {
			id = "off_b"
		}
		l, ok := b.AcquireSlot(id)
		if !ok {
			t.Fatalf("slot %d refused", i)
		}
		leases = append(leases, l)
	}
	if _, ok := b.AcquireSlot("off_b"); ok {
		t.Fatal("group in-flight bound not applied across offers")
	}
	leases[0].Release()
	if _, ok := b.AcquireSlot("off_b"); !ok {
		t.Fatal("released slot not reusable")
	}

	if err := s.DeleteOffer(ctx, "acct_o", "off_a"); err != nil {
		t.Fatal(err)
	}
	b.Invalidate("off_a")
	if err := b.RecordSpend(ctx, "off_a", CreditsPerUSD); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("spend after delete: %v", err)
	}
	if got, _ := s.GroupDailySpend(ctx, b.clock().Format("2006-01-02")); got["fpo"] != CreditsPerUSD {
		t.Fatalf("group spend after delete = %v", got)
	}
	mustCreate(t, s, testOffer("off_a2", "acct_o", "fpo"))
	_ = b.Reload(ctx)
	if got := b.SelectOffers([]string{"gpt-5.1"}, ""); len(got) != 0 {
		t.Fatalf("re-listed key escaped the ceiling: %v", ids(got))
	}

	var v int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil || v != len(storeMigrations) {
		t.Fatalf("user_version = %d, %v", v, err)
	}
}

// A ledger snapshot older than the stale bound keeps partners but routes
// open sellers at level new.
func TestOrderBookStaleAccountsDropToNew(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	src := &fakeAccounts{}
	src.set(false, openAt("acct_t", SellerLevelTrusted), partner("acct_p"))
	b.SetAccountPolicy(AccountPolicy{Source: src, SelfServe: true, Ceiling: testCeiling})
	mustCreate(t, s, testOffer("off_t", "acct_t", "fpt"))
	mustCreate(t, s, testOffer("off_p", "acct_p", "fpp"))
	_ = b.Reload(ctx)
	if b.CeilingCredits("acct_t") != 0 {
		t.Fatal("trusted seller should have no ceiling")
	}
	src.set(true)
	clk.add(time.Hour)
	_ = b.Reload(ctx)
	if a, ok := b.Account("acct_t"); !ok || a.Level() != SellerLevelNew {
		t.Fatalf("stale trusted seller = %+v %v", a, ok)
	}
	if a, ok := b.Account("acct_p"); !ok || a.Track != SellerTrackPartner {
		t.Fatalf("stale partner = %+v %v", a, ok)
	}
}
