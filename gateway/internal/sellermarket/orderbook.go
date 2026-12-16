package sellermarket

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	DefaultReloadInterval = 20 * time.Second
	MinReloadInterval     = 15 * time.Second
	MaxReloadInterval     = 30 * time.Second

	// ChronicFailureCount consecutive failures spanning at least
	// ChronicFailureWindow retire an offer until the seller runs check-again.
	ChronicFailureCount  = 100
	ChronicFailureWindow = 7 * 24 * time.Hour

	// Concurrency bounds when the seller sets none: a daily-capped offer gets
	// 4 (bounding cap overshoot), any other offer 16. A degraded offer whose
	// backoff has expired is half-open: one trial request at a time.
	defaultCappedConcurrency   = 4
	defaultUncappedConcurrency = 16

	walletRefreshAfter = 2 * time.Minute
	walletRetryAfter   = 30 * time.Second
	walletFetchesLimit = 50
	walletWorkers      = 4
	walletFetchTimeout = 3 * time.Second
)

var (
	backoff429  = []time.Duration{15 * time.Second, 20 * time.Second, 30 * time.Second}
	backoff5xx  = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}
	backoffAuth = []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour}

	errNoStore = errors.New("seller order book has no store")
)

// leasedKey remembers a leased offer's credential group so its spend is
// still charged after the offer is deleted mid-request.
type leasedKey struct {
	fp string
	at time.Time
}

// leasedKeyKeep bounds how long a lease's key is remembered (far longer than
// any routed request; entries are one per leased offer).
const leasedKeyKeep = 24 * time.Hour

// AccountSource reads every seller's ledger track and level
// (SPEC-056-R007). *LedgerClient implements it.
type AccountSource interface {
	Accounts(ctx context.Context) ([]LedgerAccount, error)
}

// AccountPolicy is the ledger-track routing policy: the self-serve switch and
// the open-track daily ceiling per level, in credits (0 = none).
type AccountPolicy struct {
	Source    AccountSource
	SelfServe bool
	Ceiling   func(level string) int64
}

// WalletSource reads a seller's Coordinator-bound payout wallet.
// *LedgerClient implements it.
type WalletSource interface {
	Summary(ctx context.Context, sellerAccountID string, limit int) (LedgerSummary, error)
}

type cachedWallet struct {
	address   string
	fetchedAt time.Time // last successful fetch
	failedAt  time.Time // last failed fetch, for retry backoff
}

// Lease is a reserved request slot on an offer. Offer and PayoutAddress are
// snapshots taken at acquisition; the router attaches them at close so a later
// pause, delete or wallet eviction cannot change the attribution. Release must
// be called exactly once per lease on every path (it is idempotent).
type Lease struct {
	Offer         Offer
	PayoutAddress string
	Release       func()
}

// Stats is a point-in-time health view for logs and ops endpoints.
type Stats struct {
	LastReloadOK        time.Time
	ReloadErrors        uint64
	AccountsErrors      uint64
	GroupSpendErrors    uint64
	LastAccountsOK      time.Time
	ActiveOffers        int
	OffersWithoutWallet int
	WalletFetchErrors   uint64
}

// OrderBook is the in-memory, price-sorted view of active seller offers. It
// reloads from the Store every interval and tracks RPM and concurrency per
// process; the daily cap is persisted (AddOfferDailySpend) and therefore
// shared across instances, but it is soft: requests count at close, so
// in-flight work can overshoot it by up to the concurrency bound.
//
// Every cache mutation bumps a generation and stamps the offer ID, so a
// Reload, Refresh or RecordFailure that read the Store earlier never
// overwrites a newer in-memory change.
type OrderBook struct {
	store          *Store
	vault          *Vault
	wallets        WalletSource
	reloadInterval time.Duration
	reloadMu       sync.Mutex
	afterRead      func() // test seam: runs after Reload's store read
	// policy, when its Source is set, routes by ledger track and level: a
	// seller is routable only once a successful accounts read covered it.
	policy AccountPolicy

	mu        sync.RWMutex
	acct      map[string]LedgerAccount // every account the last good read listed
	covered   map[string]struct{}      // sellers with offers at the last good read
	group     map[string]int64         // credential group spend on groupDay
	groupIn   map[string]int           // in-flight requests per credential group
	leasedFP  map[string]leasedKey     // offer ID -> key of its last lease
	groupDay  string
	now       func() time.Time
	byModel   map[string][]Offer
	byID      map[string]Offer
	inFlight  map[string]int
	rpm       map[string][]time.Time
	wallet    map[string]cachedWallet
	gen       uint64
	floorGen  uint64
	touched   map[string]uint64
	stats     Stats
	demand    map[string]map[string]*modelDemandCounters
	demandDay string

	stopCh    chan struct{}
	wg        sync.WaitGroup
	startOnce sync.Once
	stopOnce  sync.Once
}

// NewOrderBook builds an order book. reloadInterval is clamped to
// [MinReloadInterval, MaxReloadInterval]; zero means DefaultReloadInterval.
// A nil wallets source fails closed: no offer is selectable, because the
// Coordinator accrues nothing for sellers without a bound wallet.
func NewOrderBook(store *Store, vault *Vault, wallets WalletSource, reloadInterval time.Duration) *OrderBook {
	if reloadInterval <= 0 {
		reloadInterval = DefaultReloadInterval
	}
	return &OrderBook{
		store:          store,
		vault:          vault,
		wallets:        wallets,
		reloadInterval: min(max(reloadInterval, MinReloadInterval), MaxReloadInterval),
		now:            func() time.Time { return time.Now().UTC() },
		byModel:        map[string][]Offer{},
		byID:           map[string]Offer{},
		inFlight:       map[string]int{},
		rpm:            map[string][]time.Time{},
		wallet:         map[string]cachedWallet{},
		acct:           map[string]LedgerAccount{},
		covered:        map[string]struct{}{},
		group:          map[string]int64{},
		groupIn:        map[string]int{},
		leasedFP:       map[string]leasedKey{},
		touched:        map[string]uint64{},
		demand:         map[string]map[string]*modelDemandCounters{},
		stopCh:         make(chan struct{}),
	}
}

// SetAccountPolicy routes by ledger tracks and levels (SPEC-056-R007).
// Call before Start.
func (b *OrderBook) SetAccountPolicy(p AccountPolicy) {
	b.mu.Lock()
	b.policy = p
	b.mu.Unlock()
}

// Account returns the seller's cached ledger account and whether a
// successful accounts read covered it.
func (b *OrderBook) Account(sellerAccountID string) (LedgerAccount, bool) {
	if b == nil {
		return LedgerAccount{}, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.accountLocked(sellerAccountID)
}

// accountLocked: a seller the last good read listed has its row; one that
// had offers then but no row is open at level new; any other seller is
// unknown (fail closed). b.mu must be held.
func (b *OrderBook) accountLocked(sa string) (LedgerAccount, bool) {
	if b.accountsStaleLocked() {
		// A snapshot too old to trust keeps partners (no payout drain: the
		// Coordinator still gates payouts) but routes open sellers as new.
		if a, ok := b.acct[sa]; ok && a.Track == SellerTrackPartner {
			return a, true
		}
		if _, ok := b.acct[sa]; !ok {
			if _, ok := b.covered[sa]; !ok {
				return LedgerAccount{}, false
			}
		}
		return LedgerAccount{SellerAccountID: sa, Track: SellerTrackOpen}, true
	}
	if a, ok := b.acct[sa]; ok {
		return a, true
	}
	if _, ok := b.covered[sa]; ok {
		return LedgerAccount{SellerAccountID: sa, Track: SellerTrackOpen}, true
	}
	return LedgerAccount{}, false
}

// accountsStaleAfter bounds how long a ledger snapshot is trusted for
// trust levels after reads start failing.
func (b *OrderBook) accountsStaleLocked() bool {
	last := b.stats.LastAccountsOK
	return !last.IsZero() && b.now().UTC().Sub(last) > max(3*b.reloadInterval, 5*time.Minute)
}

// CeilingCredits is the R007 daily ceiling for sa's credential groups, in
// credits: 0 when sa is a partner or its level has none, or with no policy.
func (b *OrderBook) CeilingCredits(sa string) int64 {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	a, ok := b.accountLocked(sa)
	if b.policy.Ceiling == nil || (ok && a.Track == SellerTrackPartner) {
		return 0
	}
	return b.policy.Ceiling(a.Level())
}

// ReloadInterval reports the effective reload interval.
func (b *OrderBook) ReloadInterval() time.Duration { return b.reloadInterval }

// SetClock overrides the clock for tests.
func (b *OrderBook) SetClock(fn func() time.Time) {
	if fn == nil {
		return
	}
	b.mu.Lock()
	b.now = fn
	b.mu.Unlock()
}

func (b *OrderBook) clock() time.Time {
	b.mu.RLock()
	fn := b.now
	b.mu.RUnlock()
	return fn().UTC()
}

func (b *OrderBook) curGen() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.gen
}

// Stats returns current health counters.
func (b *OrderBook) Stats() Stats {
	b.mu.RLock()
	defer b.mu.RUnlock()
	st := b.stats
	st.ActiveOffers = len(b.byID)
	for _, o := range b.byID {
		if b.wallet[o.SellerAccountID].address == "" {
			st.OffersWithoutWallet++
		}
	}
	return st
}

// Start performs an initial reload (bounded by the reload interval) and
// then reloads every interval until ctx is done or Stop is called. The loop
// starts even if the initial reload fails (the error is returned so the
// caller can log it; later reloads retry); callers own Stop either way.
func (b *OrderBook) Start(ctx context.Context) error {
	var err error
	b.startOnce.Do(func() {
		err = b.reloadBounded(ctx)
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			t := time.NewTicker(b.reloadInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-b.stopCh:
					return
				case <-t.C:
					_ = b.reloadBounded(ctx)
				}
			}
		}()
	})
	return err
}

func (b *OrderBook) reloadBounded(ctx context.Context) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.reloadInterval)
	defer cancel()
	return b.Reload(rctx)
}

// Stop ends the reload loop and waits for it to exit.
func (b *OrderBook) Stop() {
	b.stopOnce.Do(func() { close(b.stopCh) })
	b.wg.Wait()
}

func modelKey(m string) string { return strings.ToLower(strings.TrimSpace(m)) }

// Reload replaces the cache with the Store's active offers, keeping any
// offer mutated in memory since the read began, then refreshes wallets. On a
// store error the previous cache is kept.
func (b *OrderBook) Reload(ctx context.Context) error {
	if b == nil || b.store == nil {
		return errNoStore
	}
	b.reloadMu.Lock()
	defer b.reloadMu.Unlock()
	startGen := b.curGen()
	offers, err := b.store.ListActiveOffers(ctx)
	if err != nil {
		b.mu.Lock()
		b.stats.ReloadErrors++
		b.mu.Unlock()
		return err
	}
	if b.afterRead != nil {
		b.afterRead()
	}
	b.mu.RLock()
	pol := b.policy
	b.mu.RUnlock()
	var accts map[string]LedgerAccount
	if pol.Source != nil {
		if list, aerr := pol.Source.Accounts(ctx); aerr == nil {
			accts = make(map[string]LedgerAccount, len(list))
			for _, a := range list {
				accts[a.SellerAccountID] = a
			}
		} else {
			b.mu.Lock()
			b.stats.AccountsErrors++
			n := b.stats.AccountsErrors
			b.mu.Unlock()
			if n == 1 || n%30 == 0 {
				slog.Warn("seller ledger accounts read failed; sellers no good read covered stay unroutable", "failures", n, "error", aerr)
			}
		}
	}
	day := b.clock().Format(time.DateOnly)
	groups, gerr := b.store.GroupDailySpend(ctx, day)
	byID := make(map[string]Offer, len(offers))
	for _, o := range offers {
		byID[o.ID] = o
	}
	b.mu.Lock()
	for id, o := range byID {
		if cur, ok := b.byID[id]; ok {
			byID[id] = mergeSpend(o, cur)
		}
	}
	// An ID mutated in memory after the read began keeps the live copy only
	// if both the live cache and the Store still list it; otherwise it is
	// dropped (fail closed) until the next Reload.
	for id, g := range b.touched {
		if g > startGen {
			cur, live := b.byID[id]
			if _, stored := byID[id]; live && stored {
				byID[id] = cur
			} else {
				delete(byID, id)
			}
		}
	}
	// Mutations started before this swap can no longer be ordered against it.
	clear(b.touched)
	b.gen++
	b.floorGen = b.gen
	byModel := make(map[string][]Offer)
	sellers := []string{}
	seen := map[string]struct{}{}
	for _, o := range byID {
		k := modelKey(o.Model)
		byModel[k] = append(byModel[k], o)
		if _, ok := seen[o.SellerAccountID]; !ok {
			seen[o.SellerAccountID] = struct{}{}
			sellers = append(sellers, o.SellerAccountID)
		}
	}
	if accts != nil {
		// After a failed read the last snapshot stands, and sellers it never
		// covered stay unroutable until a read succeeds.
		b.acct, b.covered = accts, seen
		b.stats.LastAccountsOK = b.now().UTC()
	}
	if gerr == nil && day >= b.groupDay {
		// Spend recorded after the read began is newer; keep the larger.
		if b.groupDay == day {
			for g, v := range b.group {
				groups[g] = max(groups[g], v)
			}
		}
		b.group, b.groupDay = groups, day
	} else if gerr != nil {
		b.stats.GroupSpendErrors++
	}
	for k := range byModel {
		b.sortOffersLocked(byModel[k])
	}
	b.byModel, b.byID = byModel, byID
	for sa := range b.wallet {
		if _, ok := seen[sa]; !ok {
			delete(b.wallet, sa)
		}
	}
	for id, n := range b.inFlight {
		if _, ok := byID[id]; !ok && n <= 0 {
			delete(b.inFlight, id)
		}
	}
	for id := range b.rpm {
		if _, ok := byID[id]; !ok {
			delete(b.rpm, id)
		}
	}
	for id, lk := range b.leasedFP {
		if b.now().Sub(lk.at) > leasedKeyKeep {
			delete(b.leasedFP, id)
		}
	}
	b.stats.LastReloadOK = b.now().UTC()
	b.mu.Unlock()
	// Wallet lookups run after the swap so a slow ledger never delays offer
	// changes; sellers still unknown stay unselectable until fetched.
	b.refreshWallets(ctx, sellers)
	return nil
}

// refreshWallets fetches wallets for sellers with no entry first, then the
// stalest, skipping entries that failed within walletRetryAfter. At most
// walletFetchesLimit lookups run per call, walletWorkers at a time.
func (b *OrderBook) refreshWallets(ctx context.Context, sellers []string) {
	if b.wallets == nil {
		return
	}
	now := b.clock()
	type due struct {
		sa   string
		last time.Time
	}
	var todo []due
	b.mu.RLock()
	for _, sa := range sellers {
		cw, ok := b.wallet[sa]
		switch {
		case ok && now.Sub(cw.failedAt) < walletRetryAfter:
		case !ok || cw.fetchedAt.IsZero():
			todo = append(todo, due{sa: sa})
		case now.Sub(cw.fetchedAt) >= walletRefreshAfter:
			todo = append(todo, due{sa: sa, last: cw.fetchedAt})
		}
	}
	b.mu.RUnlock()
	slices.SortStableFunc(todo, func(x, y due) int { return x.last.Compare(y.last) })
	todo = todo[:min(len(todo), walletFetchesLimit)]

	jobs := make(chan string)
	var wg sync.WaitGroup
	for range min(walletWorkers, len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sa := range jobs {
				b.fetchWallet(ctx, sa, now)
			}
		}()
	}
	for _, d := range todo {
		jobs <- d.sa
	}
	close(jobs)
	wg.Wait()
}

func (b *OrderBook) fetchWallet(ctx context.Context, sa string, now time.Time) {
	fctx, cancel := context.WithTimeout(ctx, walletFetchTimeout)
	sum, err := b.wallets.Summary(fctx, sa, 1)
	cancel()
	addr := ""
	if err == nil && sum.Wallet != nil {
		// An invalid address from the ledger is treated as unbound.
		if a, verr := ValidateBaseAddress(sum.Wallet.PayoutAddress); verr == nil {
			addr = a
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	cw := b.wallet[sa]
	if err != nil {
		b.stats.WalletFetchErrors++
		cw.failedAt = now
	} else {
		cw = cachedWallet{address: addr, fetchedAt: now}
	}
	b.wallet[sa] = cw
}

// RefreshWallet re-reads one seller's bound wallet now (after a bind).
func (b *OrderBook) RefreshWallet(ctx context.Context, sellerAccountID string) {
	if b == nil || b.wallets == nil || sellerAccountID == "" {
		return
	}
	b.fetchWallet(ctx, sellerAccountID, b.clock())
}

// sellerRank orders sellers at equal cost (SPEC-056-R004): partners first,
// then open sellers by higher trust level.
func sellerRank(a LedgerAccount, known bool) int {
	switch {
	case !known:
		return 4
	case a.Track == SellerTrackPartner:
		return 0
	case a.Level() == SellerLevelTrusted:
		return 1
	case a.Level() == SellerLevelEstablished:
		return 2
	}
	return 3
}

// sortOffersLocked sorts by price, with ledger ranks once a policy is set.
// b.mu must be held.
func (b *OrderBook) sortOffersLocked(offers []Offer) {
	if b.policy.Source == nil {
		sortOffersByPrice(offers, nil)
		return
	}
	sortOffersByPrice(offers, func(sa string) int {
		return sellerRank(b.accountLocked(sa))
	})
}

// sortOffersByPrice orders cheapest effective cost first; at equal cost a
// partner wins, then a higher trust level (when rank is set), then an
// explicit cost_multiplier undercut over buyback, then older offers.
func sortOffersByPrice(offers []Offer, rank func(sellerAccountID string) int) {
	slices.SortStableFunc(offers, func(a, c Offer) int {
		if fa, fc := a.EffectiveCostBps(), c.EffectiveCostBps(); fa != fc {
			return fa - fc
		}
		if rank != nil {
			if ra, rc := rank(a.SellerAccountID), rank(c.SellerAccountID); ra != rc {
				return ra - rc
			}
		}
		if a.PricingMode != c.PricingMode {
			if a.PricingMode == PricingModeCostMultiplier {
				return -1
			}
			return 1
		}
		if !a.CreatedAt.Equal(c.CreatedAt) {
			return a.CreatedAt.Compare(c.CreatedAt)
		}
		return strings.Compare(a.ID, c.ID)
	})
}

func effectiveConcurrencyCap(o Offer, now time.Time) int {
	if !o.Healthy && (o.BackoffUntil.IsZero() || !now.Before(o.BackoffUntil)) {
		return 1
	}
	if o.ConcurrencyCap > 0 {
		return o.ConcurrencyCap
	}
	if o.CapDailyCredits > 0 {
		return defaultCappedConcurrency
	}
	return defaultUncappedConcurrency
}

// eligibleLocked reports whether o may take a request at now. b.mu must be held.
func (b *OrderBook) eligibleLocked(o Offer, now time.Time) bool {
	if o.Status != OfferStatusActive || o.RouteKind != RouteKindOpenAI || !o.PricingEligible() {
		return false
	}
	if b.policy.Source != nil {
		a, ok := b.accountLocked(o.SellerAccountID)
		if !ok || (!b.policy.SelfServe && a.Track != SellerTrackPartner) {
			return false
		}
		if a.Track != SellerTrackPartner && b.policy.Ceiling != nil {
			// Spend lands at close, so in-flight work across a group's offers
			// is bounded too: overshoot stays within defaultCappedConcurrency.
			if c := b.policy.Ceiling(a.Level()); c > 0 && (b.groupSpentLocked(o.KeyFingerprint, now) >= c || b.groupIn[o.KeyFingerprint] >= defaultCappedConcurrency) {
				return false
			}
		}
	}
	if b.wallet[o.SellerAccountID].address == "" {
		return false
	}
	if !o.BackoffUntil.IsZero() && now.Before(o.BackoffUntil) {
		return false
	}
	// Remaining is clamped at 0 when capped and -1 when uncapped.
	if o.RemainingDailyCapCredits(now.Format(time.DateOnly)) == 0 {
		return false
	}
	if b.inFlight[o.ID] >= effectiveConcurrencyCap(o, now) {
		return false
	}
	if o.RPMCap > 0 && countRecent(b.rpm[o.ID], now) >= o.RPMCap {
		return false
	}
	return true
}

// SelectOffers returns eligible offers matching any of modelKeys (the
// canonical model ID and its aliases), cheapest first, skipping offers owned
// by excludeSellerAccountID (the buyer, to avoid self-dealing).
func (b *OrderBook) SelectOffers(modelKeys []string, excludeSellerAccountID string) []Offer {
	if b == nil || len(modelKeys) == 0 {
		return nil
	}
	now := b.clock()
	b.mu.RLock()
	defer b.mu.RUnlock()
	seen := map[string]struct{}{}
	var out []Offer
	for _, m := range modelKeys {
		for _, o := range b.byModel[modelKey(m)] {
			if _, dup := seen[o.ID]; dup || (excludeSellerAccountID != "" && o.SellerAccountID == excludeSellerAccountID) || !b.eligibleLocked(o, now) {
				continue
			}
			seen[o.ID] = struct{}{}
			out = append(out, o)
		}
	}
	b.sortOffersLocked(out)
	return out
}

func (b *OrderBook) groupSpentLocked(group string, now time.Time) int64 {
	if b.groupDay != now.Format(time.DateOnly) {
		return 0
	}
	return b.group[group]
}

// AcquireSlot re-checks eligibility under the write lock, reserves RPM and
// concurrency capacity, and snapshots the offer and payout address.
func (b *OrderBook) AcquireSlot(offerID string) (Lease, bool) {
	if b == nil {
		return Lease{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now().UTC()
	o, found := b.byID[offerID]
	if !found || !b.eligibleLocked(o, now) {
		return Lease{}, false
	}
	if o.RPMCap > 0 {
		b.rpm[offerID] = append(pruneRecent(b.rpm[offerID], now), now)
	}
	b.inFlight[offerID]++
	fp := o.KeyFingerprint
	b.groupIn[fp]++
	b.leasedFP[offerID] = leasedKey{fp: fp, at: now}
	var once sync.Once
	return Lease{
		Offer:         o,
		PayoutAddress: b.wallet[o.SellerAccountID].address,
		Release: func() {
			once.Do(func() {
				b.mu.Lock()
				if b.inFlight[offerID] > 0 {
					b.inFlight[offerID]--
				}
				if b.groupIn[fp]--; b.groupIn[fp] <= 0 {
					delete(b.groupIn, fp)
				}
				b.mu.Unlock()
			})
		},
	}, true
}

// DecryptOfferKey decrypts an offer's upstream key just in time.
func (b *OrderBook) DecryptOfferKey(o Offer) (string, error) {
	if b == nil || b.vault == nil {
		return "", ErrVaultKEKMissing
	}
	return b.vault.Decrypt(o.EncryptedKey, OfferAAD(o.SellerAccountID, o.ID, o.ProviderID, o.BaseURL))
}

// IsSellerFault reports whether an upstream outcome is attributable to the
// seller's credential or provider: transport/timeout (0), 401-404, 408, 429
// and 5xx. A 404 counts because Malibu has already validated the canonical
// model, so it means the seller's upstream lost the model or access to it.
// Other 4xx (400, 413, 422, ...) are buyer-caused and never penalize an
// offer. The router's fall-through set should equal this predicate.
func IsSellerFault(statusCode int) bool {
	switch {
	case statusCode == 0, statusCode == 408, statusCode == 429, statusCode >= 401 && statusCode <= 404:
		return true
	default:
		return statusCode >= 500 && statusCode <= 599
	}
}

// ComputeBackoff returns the passive backoff for a failure category:
// 429 15s..30s; 401/402/403 10m..1h; 404, 5xx, 408, timeouts and transport
// errors (statusCode 0) 30s..10m. consecutiveFailures counts this failure.
func ComputeBackoff(statusCode, consecutiveFailures int) time.Duration {
	steps := backoff5xx
	switch statusCode {
	case 429:
		steps = backoff429
	case 401, 402, 403:
		steps = backoffAuth
	}
	return steps[min(max(consecutiveFailures, 1)-1, len(steps)-1)]
}

// ClassifyFailure maps an upstream status (0 for timeout/transport) to the
// stable error code stored on the offer.
func ClassifyFailure(statusCode int) string {
	switch {
	case statusCode == 0:
		return "upstream_unreachable"
	case statusCode == 401 || statusCode == 403:
		return "upstream_auth_failed"
	case statusCode == 402:
		return "upstream_quota_exhausted"
	case statusCode == 429:
		return "upstream_rate_limited"
	case statusCode == 404:
		return "upstream_model_not_found"
	case statusCode == 504 || statusCode == 408:
		return "upstream_timeout"
	default:
		return "upstream_5xx"
	}
}

// passiveFailurePolicy is the FailureTransition used for live traffic.
func passiveFailurePolicy(o *Offer, statusCode int, now time.Time) (string, time.Duration) {
	backoff := ComputeBackoff(statusCode, o.ConsecutiveFailures)
	if o.Status == OfferStatusActive && o.ConsecutiveFailures >= ChronicFailureCount && now.Sub(o.FirstFailureAt) >= ChronicFailureWindow {
		o.Status = OfferStatusChronicFailure
		return HealthEventRetired, backoff
	}
	return HealthEventBackoff, backoff
}

// RecordFailure records a pre-first-byte seller-fault failure (statusCode 0
// for timeout/transport) and returns the offer's resulting state. Buyer-caused
// statuses are ignored and failures on an offer already in backoff are
// coalesced in memory (no store write); both return the cached offer (zero
// Offer if not cached) and a nil error.
func (b *OrderBook) RecordFailure(ctx context.Context, offerID string, statusCode int, reason string) (Offer, error) {
	if b == nil || b.store == nil {
		return Offer{}, errNoStore
	}
	now := b.clock()
	b.mu.RLock()
	cur, cached := b.byID[offerID]
	startGen := b.gen
	b.mu.RUnlock()
	if !IsSellerFault(statusCode) {
		return cur, nil
	}
	if cached && !cur.BackoffUntil.IsZero() && now.Before(cur.BackoffUntil) {
		return cur, nil
	}
	o, err := b.store.RecordOfferFailureTx(ctx, offerID, statusCode, ClassifyFailure(statusCode), reason, now, passiveFailurePolicy)
	if err != nil {
		if errors.Is(err, ErrOfferNotFound) {
			b.dropCached(offerID)
		}
		return Offer{}, err
	}
	b.putStored(ctx, o, startGen)
	return o, nil
}

// RecordSuccess clears passive failure state after a successful request.
func (b *OrderBook) RecordSuccess(ctx context.Context, offerID string) error {
	if b == nil || b.store == nil {
		return errNoStore
	}
	startGen := b.curGen()
	o, recovered, err := b.store.RecordOfferSuccessTx(ctx, offerID, b.clock())
	if err != nil {
		if errors.Is(err, ErrOfferNotFound) {
			b.dropCached(offerID)
		}
		return err
	}
	if recovered || o.Status != OfferStatusActive {
		b.putStored(ctx, o, startGen)
	}
	return nil
}

// RecordSpend adds the buyer's gross charge for a served request, in credits
// before any seller-share clamp, to the offer's daily spend. The daily cap
// protects the seller's upstream quota, so it counts what the buyer used,
// not what the seller earned.
func (b *OrderBook) RecordSpend(ctx context.Context, offerID string, buyerGrossCredits int64) error {
	if b == nil {
		return errNoStore
	}
	b.mu.RLock()
	o, ok := b.byID[offerID]
	if lk, leased := b.leasedFP[offerID]; !ok && leased {
		o.KeyFingerprint = lk.fp // deleted or dropped while serving
	}
	b.mu.RUnlock()
	o.ID = offerID
	return b.RecordOfferSpend(ctx, o, buyerGrossCredits)
}

// RecordOfferSpend is RecordSpend for a leased offer snapshot: its
// credential group (KeyFingerprint) is charged even if the offer was deleted
// while the request ran, so delete and re-list never escapes a ceiling.
func (b *OrderBook) RecordOfferSpend(ctx context.Context, o Offer, buyerGrossCredits int64) error {
	if b == nil || b.store == nil {
		return errNoStore
	}
	if buyerGrossCredits <= 0 {
		return nil
	}
	day := b.clock().Format(time.DateOnly)
	offerDay, spent, groupSpent, err := b.store.AddSpend(ctx, o.ID, o.KeyFingerprint, day, buyerGrossCredits)
	if err != nil && !errors.Is(err, ErrOfferNotFound) {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if groupSpent > 0 && o.KeyFingerprint != "" && day >= b.groupDay {
		if day > b.groupDay {
			b.group, b.groupDay = map[string]int64{}, day
		}
		b.group[o.KeyFingerprint] = max(b.group[o.KeyFingerprint], groupSpent)
	}
	if err != nil {
		b.dropCachedLocked(o.ID)
		return err
	}
	if cur, ok := b.byID[o.ID]; ok {
		b.updateInPlaceLocked(mergeSpend(cur, Offer{DailySpentDay: offerDay, DailySpentCredits: spent}))
	}
	return nil
}

// Invalidate drops an offer from the cache (after pause, patch or delete);
// a later Refresh or Reload restores it if still active.
func (b *OrderBook) Invalidate(offerID string) { b.dropCached(offerID) }

// Refresh reloads one offer from the Store into the cache and makes sure its
// seller's wallet is known.
func (b *OrderBook) Refresh(ctx context.Context, offerID string) error {
	if b == nil || b.store == nil {
		return errNoStore
	}
	startGen := b.curGen()
	o, err := b.store.GetOffer(ctx, offerID)
	if errors.Is(err, ErrOfferNotFound) {
		b.dropCached(offerID)
		return nil
	}
	if err != nil {
		return err
	}
	if err := b.putStored(ctx, o, startGen); err != nil {
		return err
	}
	b.mu.RLock()
	_, known := b.wallet[o.SellerAccountID]
	b.mu.RUnlock()
	if !known && o.Status == OfferStatusActive {
		b.RefreshWallet(ctx, o.SellerAccountID)
	}
	return nil
}

func (b *OrderBook) touchLocked(id string) {
	b.gen++
	b.touched[id] = b.gen
}

func (b *OrderBook) dropCached(offerID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropCachedLocked(offerID)
}

func (b *OrderBook) dropCachedLocked(offerID string) {
	b.touchLocked(offerID)
	b.removeLocked(offerID)
}

// putStored caches o, read from the Store at startGen. R008: an active
// offer whose key is deny-listed never routes, even if an older image
// reactivated it; a failed deny lookup drops it (fail closed) until the
// next reload.
func (b *OrderBook) putStored(ctx context.Context, o Offer, startGen uint64) error {
	if o.Status == OfferStatusActive {
		denied, err := b.store.IsDenied(ctx, o.KeyFingerprint)
		if err != nil {
			b.dropCached(o.ID)
			return err
		}
		if denied {
			o.Status = OfferStatusReported
		}
	}
	b.putCachedIfUnchanged(o, startGen)
	return nil
}

// putCachedIfUnchanged applies o, read from the Store at startGen. A newer
// in-memory change wins. If a Reload swapped in between, ordering is unknown,
// so the offer is dropped (fail closed) until the next Reload or Refresh.
func (b *OrderBook) putCachedIfUnchanged(o Offer, startGen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.touched[o.ID] > startGen {
		return
	}
	b.touchLocked(o.ID)
	if startGen < b.floorGen {
		b.removeLocked(o.ID)
		return
	}
	if o.Status != OfferStatusActive {
		b.removeLocked(o.ID)
		return
	}
	if old, ok := b.byID[o.ID]; ok {
		o = mergeSpend(o, old)
		if modelKey(old.Model) != modelKey(o.Model) {
			b.removeLocked(o.ID)
		}
	}
	b.byID[o.ID] = o
	k := modelKey(o.Model)
	list := slices.Clone(b.byModel[k])
	if i := slices.IndexFunc(list, func(x Offer) bool { return x.ID == o.ID }); i >= 0 {
		list[i] = o
	} else {
		list = append(list, o)
	}
	b.sortOffersLocked(list)
	b.byModel[k] = list
}

// mergeSpend returns o carrying the later daily spend of o and cur. Spend
// only grows within a day, so the larger value is the fresher one.
func mergeSpend(o, cur Offer) Offer {
	if cur.DailySpentDay > o.DailySpentDay || (cur.DailySpentDay == o.DailySpentDay && cur.DailySpentCredits > o.DailySpentCredits) {
		o.DailySpentDay, o.DailySpentCredits = cur.DailySpentDay, cur.DailySpentCredits
	}
	return o
}

// updateInPlaceLocked replaces a cached offer whose sort key is unchanged.
// It is used only for spend, which Reload merges monotonically, so it does
// not count as a mutation that overrides Store status.
func (b *OrderBook) updateInPlaceLocked(o Offer) {
	b.byID[o.ID] = o
	k := modelKey(o.Model)
	list := slices.Clone(b.byModel[k])
	if i := slices.IndexFunc(list, func(x Offer) bool { return x.ID == o.ID }); i >= 0 {
		list[i] = o
		b.byModel[k] = list
	}
}

func (b *OrderBook) removeLocked(offerID string) {
	o, ok := b.byID[offerID]
	if !ok {
		return
	}
	delete(b.byID, offerID)
	k := modelKey(o.Model)
	b.byModel[k] = slices.DeleteFunc(slices.Clone(b.byModel[k]), func(x Offer) bool { return x.ID == offerID })
}

func pruneRecent(ts []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-time.Minute)
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

func countRecent(ts []time.Time, now time.Time) int {
	cutoff := now.Add(-time.Minute)
	n := 0
	for _, t := range ts {
		if t.After(cutoff) {
			n++
		}
	}
	return n
}
