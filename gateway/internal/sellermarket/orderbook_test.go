package sellermarket

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestBook(t *testing.T) (*OrderBook, *Store, *testClock) {
	t.Helper()
	s := openTestStore(t)
	now := time.Now().UTC()
	clk := &testClock{t: time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, time.UTC)}
	b := NewOrderBook(s, NewTestVault(t), &fakeWallets{all: testPayoutAddr, addrs: map[string]string{}}, 0)
	b.SetClock(clk.now)
	return b, s, clk
}

func mustCreate(t *testing.T, s *Store, o Offer) Offer {
	t.Helper()
	out, err := s.CreateOffer(context.Background(), o)
	if err != nil {
		t.Fatalf("CreateOffer(%s): %v", o.ID, err)
	}
	return out
}

func ids(offers []Offer) []string {
	out := make([]string, len(offers))
	for i, o := range offers {
		out[i] = o.ID
	}
	return out
}

func TestOrderBookReloadIntervalClamp(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0: DefaultReloadInterval, time.Second: MinReloadInterval, time.Hour: MaxReloadInterval, 25 * time.Second: 25 * time.Second,
	} {
		if got := NewOrderBook(nil, nil, nil, in).ReloadInterval(); got != want {
			t.Fatalf("NewOrderBook(%v) interval = %v, want %v", in, got, want)
		}
	}
}

func TestOrderBookSortsCheapestFirstAndMatchesAliases(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	cheap := testOffer("off_cheap", "acct_a", "fp1")
	cheap.PricingMode, cheap.CostMultiplierBps = PricingModeCostMultiplier, 5_500
	mid := testOffer("off_mid", "acct_b", "fp2")
	mid.PricingMode, mid.CostMultiplierBps = PricingModeCostMultiplier, 9_000
	buyback := testOffer("off_buyback", "acct_c", "fp3")
	alias := testOffer("off_alias", "acct_d", "fp4")
	alias.Model = "GPT-5.1-Latest"
	alias.PricingMode, alias.CostMultiplierBps = PricingModeCostMultiplier, 7_000
	anth := testOffer("off_anth", "acct_e", "fp5")
	anth.RouteKind, anth.PricingMode, anth.CostMultiplierBps = RouteKindAnthropic, PricingModeCostMultiplier, 5_000
	paused := testOffer("off_paused", "acct_f", "fp6")
	paused.Status = OfferStatusInactive
	for _, o := range []Offer{buyback, mid, cheap, alias, anth, paused} {
		mustCreate(t, s, o)
	}
	if err := b.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	got := ids(b.SelectOffers([]string{"gpt-5.1", " gpt-5.1-latest ", "gpt-5.1"}, ""))
	want := []string{"off_cheap", "off_alias", "off_mid", "off_buyback"}
	if len(got) != len(want) {
		t.Fatalf("SelectOffers = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("SelectOffers = %v, want %v", got, want)
		}
	}
	if got := b.SelectOffers([]string{"unknown"}, ""); len(got) != 0 {
		t.Fatalf("unknown model = %v", ids(got))
	}
	if got := b.SelectOffers(nil, ""); got != nil {
		t.Fatal("nil keys must return nil")
	}
}

func TestOrderBookPassiveBackoffAndRecovery(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	mustCreate(t, s, testOffer("off_1", "acct_a", "fp1"))
	_ = b.Reload(ctx)

	cases := []struct {
		status int
		want   time.Duration
		code   string
	}{
		{429, 15 * time.Second, "upstream_rate_limited"},
		{503, time.Minute, "upstream_5xx"},
		{401, 40 * time.Minute, "upstream_auth_failed"},
		{0, 5 * time.Minute, "upstream_unreachable"},
	}
	for i, tc := range cases {
		o, err := b.RecordFailure(ctx, "off_1", tc.status, "r")
		if err != nil {
			t.Fatal(err)
		}
		if o.ConsecutiveFailures != i+1 || o.LastErrorCode != tc.code || !o.BackoffUntil.Equal(clk.now().Add(tc.want)) {
			t.Fatalf("failure %d: %+v", i, o)
		}
		if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 0 {
			t.Fatalf("failure %d: offer still selectable during backoff", i)
		}
		if _, ok := b.AcquireSlot("off_1"); ok {
			t.Fatal("AcquireSlot during backoff")
		}
		// Further failures during backoff are coalesced (no extra count).
		if again, _ := b.RecordFailure(ctx, "off_1", 500, "dup"); again.ConsecutiveFailures != i+1 {
			t.Fatalf("failure %d not coalesced: %d", i, again.ConsecutiveFailures)
		}
		clk.add(tc.want + time.Second)
	}
	// Buyer-caused statuses never penalize the offer.
	before, _ := s.GetOffer(ctx, "off_1")
	if o, err := b.RecordFailure(ctx, "off_1", 400, "bad request"); err != nil || o.ID != "off_1" || o.ConsecutiveFailures != before.ConsecutiveFailures {
		t.Fatalf("400 recorded: %+v %v", o, err)
	}
	if after, _ := s.GetOffer(ctx, "off_1"); after.ConsecutiveFailures != before.ConsecutiveFailures {
		t.Fatal("400 written to store")
	}
	// Half-open after backoff: exactly one trial request at a time.
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 1 {
		t.Fatal("offer must be retried after backoff expires")
	}
	trial, ok := b.AcquireSlot("off_1")
	if !ok {
		t.Fatal("half-open trial refused")
	}
	if _, ok := b.AcquireSlot("off_1"); ok {
		t.Fatal("half-open allowed a second concurrent request")
	}
	trial.Release()
	if err := b.RecordSuccess(ctx, "off_1"); err != nil {
		t.Fatal(err)
	}
	o, _ := s.GetOffer(ctx, "off_1")
	if !o.Healthy || o.ConsecutiveFailures != 0 || !o.BackoffUntil.IsZero() {
		t.Fatalf("not recovered: %+v", o)
	}
}

func TestComputeBackoffCategories(t *testing.T) {
	cases := []struct {
		status, n int
		want      time.Duration
	}{
		{429, 1, 15 * time.Second}, {429, 99, 30 * time.Second},
		{500, 1, 30 * time.Second}, {502, 99, 10 * time.Minute}, {0, 0, 30 * time.Second},
		{402, 1, 10 * time.Minute}, {403, 99, time.Hour},
	}
	for _, tc := range cases {
		if got := ComputeBackoff(tc.status, tc.n); got != tc.want {
			t.Fatalf("ComputeBackoff(%d,%d) = %v, want %v", tc.status, tc.n, got, tc.want)
		}
	}
}

func TestOrderBookChronicRetirementNeedsCountAndWindow(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	mustCreate(t, s, testOffer("off_1", "acct_a", "fp1"))
	_ = b.Reload(ctx)
	// 150 failures inside ~26h: not retired (window not met).
	for i := 0; i < 150; i++ {
		if _, err := b.RecordFailure(ctx, "off_1", 500, "x"); err != nil {
			t.Fatal(err)
		}
		clk.add(10*time.Minute + time.Second) // past each backoff
	}
	if o, _ := s.GetOffer(ctx, "off_1"); o.Status != OfferStatusActive {
		t.Fatalf("retired too early: %s", o.Status)
	}
	clk.add(ChronicFailureWindow)
	o, err := b.RecordFailure(ctx, "off_1", 500, "x")
	if err != nil || o.Status != OfferStatusChronicFailure {
		t.Fatalf("expected retirement, got %+v %v", o.Status, err)
	}
	clk.add(24 * time.Hour)
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 0 {
		t.Fatal("retired offer selectable")
	}
	_ = b.Reload(ctx)
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 0 {
		t.Fatal("retired offer reloaded")
	}
	// A success in between resets the streak and the window.
	if _, err := s.RestoreOfferTx(ctx, "acct_a", "off_1", clk.now()); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(ctx, "off_1"); err != nil {
		t.Fatal(err)
	}
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 1 {
		t.Fatal("check-again restore must re-list the offer")
	}
}

func TestOrderBookDailyCapRPMAndConcurrency(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	capped := testOffer("off_cap", "acct_a", "fp1")
	capped.CapDailyCredits = CreditsPerUSD
	mustCreate(t, s, capped)
	rpm := testOffer("off_rpm", "acct_b", "fp2")
	rpm.RPMCap = 2
	mustCreate(t, s, rpm)
	conc := testOffer("off_conc", "acct_c", "fp3")
	conc.ConcurrencyCap = 1
	mustCreate(t, s, conc)
	_ = b.Reload(ctx)

	// Daily cap: implicit concurrency bound of 4, then spend exhausts the cap.
	var rels []func()
	for i := 0; i < defaultCappedConcurrency; i++ {
		lease, ok := b.AcquireSlot("off_cap")
		rel := lease.Release
		if !ok {
			t.Fatalf("slot %d refused", i)
		}
		rels = append(rels, rel)
	}
	if _, ok := b.AcquireSlot("off_cap"); ok {
		t.Fatal("implicit concurrency bound not applied")
	}
	for _, r := range rels {
		r()
		r() // idempotent
	}
	if err := b.RecordSpend(ctx, "off_cap", CreditsPerUSD); err != nil {
		t.Fatal(err)
	}
	for _, o := range b.SelectOffers([]string{"gpt-5.1"}, "") {
		if o.ID == "off_cap" {
			t.Fatal("capped offer still selectable")
		}
	}
	clk.add(24 * time.Hour)
	if _, ok := b.AcquireSlot("off_cap"); !ok {
		t.Fatal("cap must reset on the next UTC day")
	}

	// RPM cap.
	for i := 0; i < 2; i++ {
		lease, ok := b.AcquireSlot("off_rpm")
		rel := lease.Release
		if !ok {
			t.Fatalf("rpm slot %d refused", i)
		}
		rel()
	}
	if _, ok := b.AcquireSlot("off_rpm"); ok {
		t.Fatal("rpm cap not applied")
	}
	clk.add(61 * time.Second)
	if _, ok := b.AcquireSlot("off_rpm"); !ok {
		t.Fatal("rpm window must slide")
	}

	// Explicit concurrency cap.
	lease, ok := b.AcquireSlot("off_conc")
	rel := lease.Release
	if !ok {
		t.Fatal("conc slot refused")
	}
	if _, ok := b.AcquireSlot("off_conc"); ok {
		t.Fatal("concurrency cap not applied")
	}
	rel()
	if _, ok := b.AcquireSlot("off_conc"); !ok {
		t.Fatal("released slot not reusable")
	}
	if _, ok := b.AcquireSlot("missing"); ok {
		t.Fatal("unknown offer acquired")
	}
}

func TestOrderBookInvalidateRefreshAndDeletedOffers(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	mustCreate(t, s, testOffer("off_1", "acct_a", "fp1"))
	_ = b.Reload(ctx)
	inactive := OfferStatusInactive
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &inactive}); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(ctx, "off_1"); err != nil {
		t.Fatal(err)
	}
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 0 {
		t.Fatal("paused offer selectable after refresh")
	}
	active := OfferStatusActive
	_, _ = s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &active})
	_ = b.Refresh(ctx, "off_1")
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 1 {
		t.Fatal("re-activated offer missing")
	}
	b.Invalidate("off_1")
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 0 {
		t.Fatal("invalidated offer selectable")
	}
	_ = b.Reload(ctx)
	if err := s.DeleteOffer(ctx, "acct_a", "off_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.RecordFailure(ctx, "off_1", 500, "x"); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("deleted offer failure: %v", err)
	}
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 0 {
		t.Fatal("deleted offer still cached")
	}
	if err := b.RecordSpend(ctx, "off_1", 5); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("deleted offer spend: %v", err)
	}
}

func TestOrderBookDecryptAndStartStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, s, _ := newTestBook(t)
	o := testOffer("off_1", "acct_a", "fp1")
	ct, err := b.vault.Encrypt("sk-live-secret", OfferAAD(o.SellerAccountID, o.ID, o.ProviderID, o.BaseURL))
	if err != nil {
		t.Fatal(err)
	}
	o.EncryptedKey = ct
	mustCreate(t, s, o)
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer b.Stop()
	got := b.SelectOffers([]string{"gpt-5.1"}, "")
	if len(got) != 1 {
		t.Fatal("Start must load offers")
	}
	key, err := b.DecryptOfferKey(got[0])
	if err != nil || key != "sk-live-secret" {
		t.Fatalf("DecryptOfferKey = %q, %v", key, err)
	}
	moved := got[0]
	moved.SellerAccountID = "acct_attacker"
	if _, err := b.DecryptOfferKey(moved); err == nil {
		t.Fatal("decrypt must bind to the offer's seller account")
	}
	b.Stop()
	b.Stop()
}

const testPayoutAddr = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"

type fakeWallets struct {
	mu    sync.Mutex
	all   string
	addrs map[string]string
	fail  bool
	calls int
}

func (f *fakeWallets) Summary(_ context.Context, sa string, _ int) (LedgerSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail {
		return LedgerSummary{}, unavailable()
	}
	out := LedgerSummary{SellerAccountID: sa}
	a := f.addrs[sa]
	if a == "" {
		a = f.all
	}
	if a != "" {
		out.Wallet = &LedgerWallet{SellerAccountID: sa, PayoutAddress: a}
	}
	return out, nil
}

func TestOrderBookBoundWalletGatesSelection(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	mustCreate(t, s, testOffer("off_bound", "acct_a", "fp1"))
	mustCreate(t, s, testOffer("off_unbound", "acct_b", "fp2"))
	mustCreate(t, s, testOffer("off_garbage", "acct_c", "fp3"))
	_, addrA := testWallet(t)
	_, addrB := testWallet(t)
	ws := b.wallets.(*fakeWallets)
	ws.all = ""
	ws.addrs["acct_a"] = addrA
	ws.addrs["acct_c"] = "0xnot-an-address"
	if err := b.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	got := ids(b.SelectOffers([]string{"gpt-5.1"}, ""))
	if len(got) != 1 || got[0] != "off_bound" {
		t.Fatalf("selection = %v", got)
	}
	lease, ok := b.AcquireSlot("off_bound")
	if !ok || lease.PayoutAddress != addrA || lease.Offer.ID != "off_bound" {
		t.Fatalf("lease = %+v %v", lease, ok)
	}
	lease.Release()
	if st := b.Stats(); st.ActiveOffers != 3 || st.OffersWithoutWallet != 2 || st.LastReloadOK.IsZero() {
		t.Fatalf("stats = %+v", st)
	}
	if _, ok := b.AcquireSlot("off_unbound"); ok {
		t.Fatal("seller without a bound wallet acquired a slot")
	}
	// Fresh cache entries are not refetched on every reload.
	calls := ws.calls
	_ = b.Reload(ctx)
	if ws.calls != calls {
		t.Fatalf("refetched fresh wallets: %d -> %d", calls, ws.calls)
	}
	// Seller binds later; picked up after the refresh window.
	ws.mu.Lock()
	ws.addrs["acct_b"] = addrB
	ws.mu.Unlock()
	clk.add(walletRefreshAfter + time.Second)
	_ = b.Reload(ctx)
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 2 {
		t.Fatal("newly bound seller not selectable after refresh")
	}
	// Ledger outage keeps last known wallets instead of dropping sellers.
	ws.mu.Lock()
	ws.fail = true
	ws.mu.Unlock()
	clk.add(walletRefreshAfter + time.Second)
	_ = b.Reload(ctx)
	if len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 2 || b.Stats().WalletFetchErrors == 0 {
		t.Fatal("ledger outage dropped cached wallets")
	}
	// Sellers with no active offers are evicted.
	// A lease taken before deletion keeps its payout snapshot.
	held, ok := b.AcquireSlot("off_unbound")
	if !ok || held.PayoutAddress != addrB {
		t.Fatalf("held lease = %+v", held)
	}
	_ = s.DeleteOffer(ctx, "acct_b", "off_unbound")
	b.Invalidate("off_unbound")
	_ = b.Reload(ctx)
	if held.PayoutAddress != addrB {
		t.Fatal("lease snapshot changed")
	}
	held.Release()
	// Excluding the buyer's own seller account.
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "acct_a")); len(got) != 0 {
		t.Fatalf("self-dealing offer selected: %v", got)
	}
}

func TestOrderBookReloadNeverResurrectsNewerMutation(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	mustCreate(t, s, testOffer("off_1", "acct_a", "fp1"))
	_ = b.Reload(ctx)
	// Pause Reload after its store read (snapshot still lists off_1), then
	// delete and drop the offer before the swap: the stale snapshot must lose.
	pauseReloadAfterRead(t, b, func() {
		_ = s.DeleteOffer(ctx, "acct_a", "off_1")
		b.Invalidate("off_1")
	})
	if got := b.SelectOffers([]string{"gpt-5.1"}, ""); len(got) != 0 {
		t.Fatalf("deleted offer resurrected: %v", ids(got))
	}
	if _, ok := b.AcquireSlot("off_1"); ok {
		t.Fatal("deleted offer acquired")
	}
	// A store read that started before a Reload swap fails closed.
	mustCreate(t, s, testOffer("off_2", "acct_a", "fp2"))
	_ = b.Reload(ctx)
	stale := b.curGen() - 1
	o, _ := s.GetOffer(ctx, "off_2")
	_ = b.Reload(ctx)
	b.putCachedIfUnchanged(o, stale)
	if _, ok := b.AcquireSlot("off_2"); ok {
		t.Fatal("pre-reload write applied")
	}
}

func TestOrderBookWalletRefreshPrefersMissingSellers(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	ws := b.wallets.(*fakeWallets)
	for i := 0; i < walletFetchesLimit+20; i++ {
		mustCreate(t, s, testOffer(fmt.Sprintf("off_%03d", i), fmt.Sprintf("acct_%03d", i), fmt.Sprintf("fp%d", i)))
	}
	_ = b.Reload(ctx) // fetches the first walletFetchesLimit sellers
	clk.add(walletRefreshAfter + time.Second)
	_ = b.Reload(ctx) // all entries stale; the 20 never-fetched sellers go first
	if st := b.Stats(); st.OffersWithoutWallet != 0 {
		t.Fatalf("sellers starved: %+v (calls=%d)", st, ws.calls)
	}
}

func TestOrderBookSpendNeverPinsStaleStatus(t *testing.T) {
	ctx := context.Background()
	b, s, clk := newTestBook(t)
	o := testOffer("off_1", "acct_a", "fp1")
	o.CapDailyCredits = 5000
	mustCreate(t, s, o)
	_ = b.Reload(ctx)
	// Paused elsewhere (no Invalidate here), spend lands during Reload's read.
	inactive := OfferStatusInactive
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &inactive}); err != nil {
		t.Fatal(err)
	}
	pauseReloadAfterRead(t, b, func() {
		// A live mutation of the store-paused offer during the read.
		if _, err := b.RecordFailure(ctx, "off_1", 503, "x"); err != nil {
			t.Error(err)
		}
		if err := b.RecordSpend(ctx, "off_1", 400); err != nil {
			t.Error(err)
		}
	})
	if _, ok := b.AcquireSlot("off_1"); ok {
		t.Fatal("store-paused offer kept by spend update")
	}
	// Spend merges monotonically across Reload.
	active := OfferStatusActive
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &active}); err != nil {
		t.Fatal(err)
	}
	_ = b.Reload(ctx)
	if err := b.RecordSpend(ctx, "off_1", 999); err != nil {
		t.Fatal(err)
	}
	clk.add(31 * time.Second) // past the 503 backoff recorded during the pause
	_ = b.Reload(ctx)
	if b.byID["off_1"].DailySpentCredits != 1399 || len(b.SelectOffers([]string{"gpt-5.1"}, "")) != 1 {
		t.Fatalf("spend = %d", b.byID["off_1"].DailySpentCredits)
	}
	// Upstream 404 is a seller fault (model gone); 400 is not.
	if !IsSellerFault(404) || IsSellerFault(400) || IsSellerFault(422) || ClassifyFailure(404) != "upstream_model_not_found" {
		t.Fatal("404/400 classification")
	}
}

// pauseReloadAfterRead starts a Reload, runs mutate once its store read has
// returned but before the cache swap, and waits for the Reload to finish.
func pauseReloadAfterRead(t *testing.T, b *OrderBook, mutate func()) {
	t.Helper()
	read, proceed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	b.afterRead = func() { close(read); <-proceed }
	go func() { _ = b.Reload(context.Background()); close(done) }()
	<-read
	mutate()
	close(proceed)
	<-done
	b.afterRead = nil
}

func TestOrderBookDailyCapOvershootStaysClosed(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	o := testOffer("off_cap", "acct_a", "fp1")
	o.CapDailyCredits = 1000
	mustCreate(t, s, o)
	mustCreate(t, s, testOffer("off_free", "acct_a", "fp2"))
	_ = b.Reload(ctx)
	// In-flight overshoot: spend past the cap must keep the offer closed.
	if err := b.RecordSpend(ctx, "off_cap", 1500); err != nil {
		t.Fatal(err)
	}
	if err := b.RecordSpend(ctx, "off_cap", 700); err != nil {
		t.Fatal(err)
	}
	_ = b.Reload(ctx)
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 1 || got[0] != "off_free" {
		t.Fatalf("selection after overshoot = %v", got)
	}
	if _, ok := b.AcquireSlot("off_cap"); ok {
		t.Fatal("overshot offer acquired")
	}
}

// SPEC-056-R006 self-serve switch: a seller filter keeps non-partner offers
// out of selection and slot acquisition, whatever their health or wallet.
func TestOrderBookSellerFilterLimitsRouting(t *testing.T) {
	ctx := context.Background()
	b, s, _ := newTestBook(t)
	mustCreate(t, s, testOffer("off_partner", "acct_partner", "fp1"))
	mustCreate(t, s, testOffer("off_open", "acct_open", "fp2"))
	b.SetSellerFilter(func(sa string) bool { return sa == "acct_partner" })
	if err := b.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 1 || got[0] != "off_partner" {
		t.Fatalf("selection = %v", got)
	}
	if _, ok := b.AcquireSlot("off_open"); ok {
		t.Fatal("non-partner offer acquired a slot")
	}
	b.SetSellerFilter(nil)
	if got := ids(b.SelectOffers([]string{"gpt-5.1"}, "")); len(got) != 2 {
		t.Fatalf("selection with no filter = %v", got)
	}
}
