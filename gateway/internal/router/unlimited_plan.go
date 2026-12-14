package router

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Unlimited Plan (SPEC-005 Appendix I.7). The coordinator decides entitlement
// at admit and reports it as unlimited_applied; the gateway then:
//   - runs the request in a per-account pool of unlimitedSlotsPerAccount
//     slots, apart from the account's other routed traffic,
//   - marks the upstream request X-Malibu-Traffic-Class: unlimited so the
//     control plane only uses legs under the Unlimited cost ceiling,
//   - never routes it to a seller offer, and
//   - stops treating a subscriber whose balance the fee used up as a free
//     account on the covered model.
const (
	unlimitedSlotsPerAccount      = 2
	unlimitedMaxWaitersPerAccount = 2
	unlimitedMaxEntitledEntries   = 4096
	// trafficClassHeader is set by the gateway only; client copies are never
	// forwarded because routed upstream requests carry allowlisted headers.
	trafficClassHeader    = "X-Malibu-Traffic-Class"
	trafficClassUnlimited = "unlimited"
	waitForSlotHeader     = "X-Wait-For-Slot"
	// unlimitedEntitlementTTL bounds how long an Unlimited admit lifts the
	// free-account bounds for the covered model without another admit.
	unlimitedEntitlementTTL = 5 * time.Minute
)

type unlimitedTrafficClassKey struct{}

func withUnlimitedTrafficClass(ctx context.Context) context.Context {
	return context.WithValue(ctx, unlimitedTrafficClassKey{}, true)
}

func isUnlimitedTrafficClass(ctx context.Context) bool {
	v, _ := ctx.Value(unlimitedTrafficClassKey{}).(bool)
	return v
}

// waitForUnlimitedSlot reports whether the caller accepts waiting for a slot.
// Only an explicit false (X-Wait-For-Slot: false) asks to fail fast.
func waitForUnlimitedSlot(r *http.Request) bool {
	for _, v := range r.Header.Values(waitForSlotHeader) {
		if strings.EqualFold(strings.TrimSpace(v), "false") {
			return false
		}
	}
	return true
}

// unlimitedSlots is the per-account Unlimited Plan concurrency pool. Its zero
// value is ready to use.
type unlimitedSlots struct {
	mu       sync.Mutex
	accounts map[string]*unlimitedAccountSlots
}

type unlimitedAccountSlots struct {
	places  chan struct{}
	refs    int
	waiters int
	probing int
}

const unlimitedNegativeEntitlementTTL = 30 * time.Second

func (u *unlimitedSlots) ref(accountID string) *unlimitedAccountSlots {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.accounts == nil {
		u.accounts = make(map[string]*unlimitedAccountSlots)
	}
	a := u.accounts[accountID]
	if a == nil {
		a = &unlimitedAccountSlots{places: make(chan struct{}, unlimitedSlotsPerAccount)}
		u.accounts[accountID] = a
	}
	a.refs++
	return a
}

func (u *unlimitedSlots) unref(accountID string, a *unlimitedAccountSlots) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if a.refs--; a.refs == 0 && u.accounts[accountID] == a {
		delete(u.accounts, accountID)
	}
}

// tryAcquirePreAdmitProbe reserves a bounded pre-admit slot so an account whose
// general routed concurrency is capped (e.g. free/instant or full PAYG) can
// still probe coordinator admission for UnlimitedApplied up to 2 concurrent checks.
func (u *unlimitedSlots) tryAcquirePreAdmitProbe(accountID string) (func(), bool) {
	a := u.ref(accountID)
	u.mu.Lock()
	if a.probing >= unlimitedSlotsPerAccount {
		u.mu.Unlock()
		u.unref(accountID, a)
		return nil, false
	}
	a.probing++
	u.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			u.mu.Lock()
			a.probing--
			u.mu.Unlock()
			u.unref(accountID, a)
		})
	}, true
}

// acquire takes one of the account's Unlimited slots. With wait it blocks up
// to maxWait or until ctx ends (up to unlimitedMaxWaitersPerAccount waiters);
// otherwise it fails at once.
func (u *unlimitedSlots) acquire(ctx context.Context, accountID string, wait bool, maxWait time.Duration) (func(), bool) {
	a := u.ref(accountID)
	var once sync.Once
	release := func() {
		once.Do(func() {
			<-a.places
			u.unref(accountID, a)
		})
	}
	select {
	case a.places <- struct{}{}:
		return release, true
	default:
	}
	if !wait || maxWait <= 0 {
		u.unref(accountID, a)
		return nil, false
	}
	u.mu.Lock()
	if a.waiters >= unlimitedMaxWaitersPerAccount {
		u.mu.Unlock()
		u.unref(accountID, a)
		return nil, false
	}
	a.waiters++
	u.mu.Unlock()
	leaveWaiter := func() {
		u.mu.Lock()
		a.waiters--
		u.mu.Unlock()
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case a.places <- struct{}{}:
		leaveWaiter()
		return release, true
	case <-timer.C:
	case <-ctx.Done():
	}
	leaveWaiter()
	u.unref(accountID, a)
	return nil, false
}

// inFlight reports the account's occupied Unlimited slots (tests).
func (u *unlimitedSlots) inFlight(accountID string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	if a := u.accounts[accountID]; a != nil {
		return len(a.places)
	}
	return 0
}

type unlimitedEntitledKey struct {
	accountID string
	modelID   string
}

type unlimitedEntitlementEntry struct {
	entitled bool
	until    time.Time
}

// noteUnlimitedAdmit records what the coordinator said about the account on
// modelID: an Unlimited admit marks it entitled for 5 minutes; a normal or
// unfunded admit records a brief negative mark (30 s) so non-Unlimited bursts
// fail fast without repeatedly probing admission past account concurrency.
func (s *Server) noteUnlimitedAdmit(accountID, modelID string, applied bool) {
	if accountID == "" || modelID == "" {
		return
	}
	key := unlimitedEntitledKey{accountID: accountID, modelID: modelID}
	now := s.now()
	ttl := unlimitedNegativeEntitlementTTL
	if applied {
		ttl = unlimitedEntitlementTTL
	}
	s.unlimitedEntitledMu.Lock()
	defer s.unlimitedEntitledMu.Unlock()
	if s.unlimitedEntitled == nil {
		s.unlimitedEntitled = make(map[unlimitedEntitledKey]unlimitedEntitlementEntry)
	}
	if len(s.unlimitedEntitled) >= unlimitedMaxEntitledEntries {
		for k, e := range s.unlimitedEntitled {
			if !now.Before(e.until) {
				delete(s.unlimitedEntitled, k)
			}
		}
		// Still full after pruning expired entries: drop arbitrary entries
		// down below the cap so unbounded keys never grow memory.
		for k := range s.unlimitedEntitled {
			if len(s.unlimitedEntitled) < unlimitedMaxEntitledEntries {
				break
			}
			delete(s.unlimitedEntitled, k)
		}
	}
	s.unlimitedEntitled[key] = unlimitedEntitlementEntry{entitled: applied, until: now.Add(ttl)}
}

// unlimitedEntitledFor reports whether a recent admit showed the account
// entitled to the Unlimited Plan on the routed model that model resolves to.
func (s *Server) unlimitedEntitledFor(accountID, model string) bool {
	if accountID == "" || model == "" || s.routerBackend == nil {
		return false
	}
	cfg, routed := s.routerBackend.matchModel(model)
	if !routed {
		return false
	}
	key := unlimitedEntitledKey{accountID: accountID, modelID: cfg.ID}
	now := s.now()
	s.unlimitedEntitledMu.Lock()
	defer s.unlimitedEntitledMu.Unlock()
	entry, ok := s.unlimitedEntitled[key]
	if !ok {
		return false
	}
	if !now.Before(entry.until) {
		delete(s.unlimitedEntitled, key)
		return false
	}
	return entry.entitled
}

// unlimitedNegativeCached reports whether a recent admit showed accountID is
// NOT entitled to the Unlimited Plan on modelID.
func (s *Server) unlimitedNegativeCached(accountID, modelID string) bool {
	if accountID == "" || modelID == "" {
		return false
	}
	key := unlimitedEntitledKey{accountID: accountID, modelID: modelID}
	now := s.now()
	s.unlimitedEntitledMu.Lock()
	defer s.unlimitedEntitledMu.Unlock()
	entry, ok := s.unlimitedEntitled[key]
	if !ok {
		return false
	}
	if !now.Before(entry.until) {
		delete(s.unlimitedEntitled, key)
		return false
	}
	return !entry.entitled
}
