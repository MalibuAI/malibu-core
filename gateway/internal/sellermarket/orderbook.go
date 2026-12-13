package sellermarket

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultReloadInterval      = 20 * time.Second
	ChronicFailureCount        = 100
	ChronicFailureWindow       = 7 * 24 * time.Hour
	defaultCapDailyConcurrency = 4
)

// OrderBook holds an in-memory, price-sorted view of active healthy seller offers
// and implements passive health tracking with category backoff.
type OrderBook struct {
	store          *Store
	vault          *Vault
	reloadInterval time.Duration
	now            func() time.Time

	mu         sync.RWMutex
	byModel    map[string][]Offer
	byID       map[string]Offer
	inFlight   map[string]int
	rpmWindow  map[string][]time.Time
	lastReload time.Time
	stopCh     chan struct{}
	wg         sync.WaitGroup
	startOnce  sync.Once
	stopOnce   sync.Once
}

// NewOrderBook creates an in-memory order book backed by store and vault.
func NewOrderBook(store *Store, vault *Vault, reloadInterval time.Duration) *OrderBook {
	if reloadInterval <= 0 {
		reloadInterval = DefaultReloadInterval
	}
	return &OrderBook{
		store:          store,
		vault:          vault,
		reloadInterval: reloadInterval,
		now:            func() time.Time { return time.Now().UTC() },
		byModel:        make(map[string][]Offer),
		byID:           make(map[string]Offer),
		inFlight:       make(map[string]int),
		rpmWindow:      make(map[string][]time.Time),
		stopCh:         make(chan struct{}),
	}
}

// SetClock overrides the clock (for deterministic unit tests).
func (b *OrderBook) SetClock(fn func() time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fn != nil {
		b.now = fn
	}
}

func (b *OrderBook) currentTime(override time.Time) time.Time {
	if !override.IsZero() {
		return override
	}
	b.mu.RLock()
	fn := b.now
	b.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now().UTC()
}

// Start begins the background 15-30s periodic reload and challenge-pruning loop.
func (b *OrderBook) Start(ctx context.Context) {
	b.startOnce.Do(func() {
		_ = b.Reload(ctx)
		if b.store != nil {
			_ = b.store.PruneExpiredSIWEChallenges(ctx, b.currentTime(time.Time{}))
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			ticker := time.NewTicker(b.reloadInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-b.stopCh:
					return
				case <-ticker.C:
					_ = b.Reload(context.Background())
					if b.store != nil {
						_ = b.store.PruneExpiredSIWEChallenges(context.Background(), b.currentTime(time.Time{}))
					}
				}
			}
		}()
	})
}

// Stop terminates the background reload loop and waits for in-flight ticks to exit.
func (b *OrderBook) Stop() {
	b.stopOnce.Do(func() {
		close(b.stopCh)
	})
	b.wg.Wait()
}

// Reload loads all active offers from storage and sorts them per model
// cheapest effective cost first (cost_multiplier undercuts -> buyback).
func (b *OrderBook) Reload(ctx context.Context) error {
	if b == nil || b.store == nil {
		return nil
	}
	offers, err := b.store.ListActiveOffers(ctx)
	if err != nil {
		return err
	}
	byModel := make(map[string][]Offer)
	byID := make(map[string]Offer, len(offers))
	for _, o := range offers {
		key := strings.ToLower(strings.TrimSpace(o.Model))
		byModel[key] = append(byModel[key], o)
		byID[o.ID] = o
	}
	for k := range byModel {
		sortOffersByPrice(byModel[k])
	}

	b.mu.Lock()
	b.byModel = byModel
	b.byID = byID
	for id, count := range b.inFlight {
		if _, ok := byID[id]; !ok && count <= 0 {
			delete(b.inFlight, id)
		}
	}
	for id := range b.rpmWindow {
		if _, ok := byID[id]; !ok {
			delete(b.rpmWindow, id)
		}
	}
	if b.now != nil {
		b.lastReload = b.now()
	} else {
		b.lastReload = time.Now().UTC()
	}
	b.mu.Unlock()
	return nil
}

func sortOffersByPrice(offers []Offer) {
	sort.SliceStable(offers, func(i, j int) bool {
		fi := offers[i].EffectiveCostFactor()
		fj := offers[j].EffectiveCostFactor()
		if fi != fj {
			return fi < fj
		}
		// Tie-break: explicit cost_multiplier undercuts before buyback.
		if offers[i].PricingMode != offers[j].PricingMode {
			return offers[i].PricingMode == PricingModeCostMultiplier
		}
		if !offers[i].CreatedAt.Equal(offers[j].CreatedAt) {
			return offers[i].CreatedAt.Before(offers[j].CreatedAt)
		}
		return offers[i].ID < offers[j].ID
	})
}

// SelectOffers returns active, non-backing-off, under-cap, OpenAI-compatible
// offers for model, ordered cheapest effective cost first.
// Zero background pings are sent while offers are healthy.
func (b *OrderBook) SelectOffers(model string, now time.Time) []Offer {
	return b.SelectOffersForKeys([]string{model}, now)
}

func effectiveOfferConcurrencyCap(o Offer) int {
	if o.ConcurrencyCap > 0 {
		return o.ConcurrencyCap
	}
	if o.CapDailyUSD > 0 {
		return defaultCapDailyConcurrency
	}
	return 0
}

// SelectOffersForKeys returns active, eligible offers matching any of the
// provided canonical model IDs / aliases, deduplicated and sorted cheapest first.
func (b *OrderBook) SelectOffersForKeys(models []string, now time.Time) []Offer {
	if b == nil || len(models) == 0 {
		return nil
	}
	now = b.currentTime(now)
	day := now.UTC().Format("2006-01-02")

	b.mu.RLock()
	seen := make(map[string]struct{})
	out := make([]Offer, 0)
	for _, m := range models {
		key := strings.ToLower(strings.TrimSpace(m))
		if key == "" {
			continue
		}
		for _, o := range b.byModel[key] {
			if _, dup := seen[o.ID]; dup {
				continue
			}
			if o.Status != OfferStatusActive {
				continue
			}
			// Guard against wire-protocol mismatch: live router_backend dispatch
			// currently speaks OpenAI /chat/completions.
			if o.RouteKind != RouteKindOpenAI {
				continue
			}
			// If backing off, wait until BackoffUntil expires (passive recovery probe).
			if !o.Healthy && !o.BackoffUntil.IsZero() && now.Before(o.BackoffUntil) {
				continue
			}
			// Daily USD spend cap check.
			if o.CapDailyUSD > 0 && o.RemainingDailyCapUSD(day) <= 0 {
				continue
			}
			// Concurrency cap check (bounded by defaultCapDailyConcurrency when CapDailyUSD > 0).
			if concCap := effectiveOfferConcurrencyCap(o); concCap > 0 && b.inFlight[o.ID] >= concCap {
				continue
			}
			// Optional RPM cap check.
			if o.RPMCap > 0 && countRecentRPM(b.rpmWindow[o.ID], now) >= o.RPMCap {
				continue
			}
			seen[o.ID] = struct{}{}
			out = append(out, o)
		}
	}
	b.mu.RUnlock()
	if len(out) > 1 {
		sortOffersByPrice(out)
	}
	return out
}

// AcquireSlot reserves concurrency and RPM capacity for an offer attempt.
// Fails closed if the offer has been paused, deleted, or retired since selection.
func (b *OrderBook) AcquireSlot(offerID string, now time.Time) (func(), bool) {
	if b == nil {
		return func() {}, true
	}
	now = b.currentTime(now)
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.byID[offerID]
	if !ok || o.Status != OfferStatusActive {
		return nil, false
	}
	if !o.Healthy && !o.BackoffUntil.IsZero() && now.Before(o.BackoffUntil) {
		return nil, false
	}
	if o.CapDailyUSD > 0 && o.RemainingDailyCapUSD(now.UTC().Format("2006-01-02")) <= 0 {
		return nil, false
	}
	if concCap := effectiveOfferConcurrencyCap(o); concCap > 0 && b.inFlight[offerID] >= concCap {
		return nil, false
	}
	if o.RPMCap > 0 {
		pruned := pruneRPM(b.rpmWindow[offerID], now)
		if len(pruned) >= o.RPMCap {
			b.rpmWindow[offerID] = pruned
			return nil, false
		}
		b.rpmWindow[offerID] = append(pruned, now)
	}
	b.inFlight[offerID]++
	released := false
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if released {
			return
		}
		released = true
		if b.inFlight[offerID] > 0 {
			b.inFlight[offerID]--
		}
	}, true
}

// DecryptOfferKey decrypts the offer's API key just-in-time for an upstream call.
func (b *OrderBook) DecryptOfferKey(o Offer) (string, error) {
	if b == nil || b.vault == nil {
		return "", ErrVaultKEKMissing
	}
	return b.vault.Decrypt(o.EncryptedKey, OfferAAD(o.SellerAccountID, o.ID, o.ProviderID, o.BaseURL))
}

// ComputeBackoff computes category-specific passive backoff durations:
//   - 429: 15s -> 20s -> 30s
//   - 5xx / timeout (0): 30s -> 1m -> 2m -> 5m -> 10m
//   - 401 / 402 / 403: 10m -> 20m -> 40m -> 1h (auto-heals daily-resetting quotas)
func ComputeBackoff(statusCode int, consecutiveFailures int) time.Duration {
	if consecutiveFailures < 1 {
		consecutiveFailures = 1
	}
	switch {
	case statusCode == 429:
		steps := []time.Duration{15 * time.Second, 20 * time.Second, 30 * time.Second}
		idx := min(consecutiveFailures-1, len(steps)-1)
		return steps[idx]
	case statusCode == 401 || statusCode == 402 || statusCode == 403:
		steps := []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 1 * time.Hour}
		idx := min(consecutiveFailures-1, len(steps)-1)
		return steps[idx]
	default:
		// 5xx, transport errors, timeouts
		steps := []time.Duration{30 * time.Second, 1 * time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}
		idx := min(consecutiveFailures-1, len(steps)-1)
		return steps[idx]
	}
}

// RecordFailure applies atomic passive backoff on a live request failure and retires
// the offer as system:chronic_failure after 100 consecutive failures over 7 days.
func (b *OrderBook) RecordFailure(ctx context.Context, offerID string, statusCode int, reason string, now time.Time) (Offer, error) {
	now = b.currentTime(now)
	if b.store != nil {
		updated, err := b.store.RecordOfferFailureTx(ctx, offerID, statusCode, reason, now)
		if err != nil {
			if err == ErrOfferNotFound {
				b.removeCachedOffer(offerID)
			}
			return Offer{}, err
		}
		b.updateCachedOffer(updated)
		return updated, nil
	}
	b.mu.Lock()
	o, ok := b.byID[offerID]
	b.mu.Unlock()
	if !ok {
		return Offer{}, ErrOfferNotFound
	}
	o.Healthy = false
	o.ConsecutiveFailures++
	if o.FirstFailureAt.IsZero() {
		o.FirstFailureAt = now
	}
	o.LastErrorStatus = statusCode
	o.LastErrorCode = classifyErrorCode(statusCode)
	o.LastErrorMessage = reason
	o.BackoffUntil = now.Add(ComputeBackoff(statusCode, o.ConsecutiveFailures))
	if o.Status == OfferStatusActive && o.ConsecutiveFailures >= ChronicFailureCount && now.Sub(o.FirstFailureAt) >= ChronicFailureWindow {
		o.Status = OfferStatusChronicFailure
	}
	b.updateCachedOffer(o)
	return o, nil
}

// RecordSuccess atomically marks an offer healthy and resets failure streaks
// while preserving inactive status and removing deleted offers from cache.
func (b *OrderBook) RecordSuccess(ctx context.Context, offerID string, now time.Time) error {
	now = b.currentTime(now)
	if b.store != nil {
		updated, recovered, err := b.store.RecordOfferSuccessTx(ctx, offerID, now)
		if err != nil {
			if err == ErrOfferNotFound {
				b.removeCachedOffer(offerID)
			}
			return err
		}
		if recovered || updated.Status != OfferStatusActive {
			b.updateCachedOffer(updated)
		}
		return nil
	}
	return nil
}

// IncrementDailySpent updates an offer's cached daily_spent_usd counter without
// scanning all rows from SQLite on every request.
func (b *OrderBook) IncrementDailySpent(offerID, day string, deltaUSD float64) {
	if b == nil || offerID == "" || day == "" || deltaUSD <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.byID[offerID]
	if !ok {
		return
	}
	if o.DailySpentDay < day {
		o.DailySpentDay = day
		o.DailySpentUSD = roundUSD(deltaUSD)
	} else if o.DailySpentDay == day {
		o.DailySpentUSD = roundUSD(o.DailySpentUSD + deltaUSD)
	}
	b.byID[offerID] = o
	key := strings.ToLower(strings.TrimSpace(o.Model))
	list := b.byModel[key]
	for i := range list {
		if list[i].ID == offerID {
			list[i] = o
			break
		}
	}
}

func (b *OrderBook) removeCachedOffer(offerID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.byID[offerID]
	if !ok {
		return
	}
	delete(b.byID, offerID)
	key := strings.ToLower(strings.TrimSpace(o.Model))
	list := b.byModel[key]
	filtered := list[:0]
	for _, item := range list {
		if item.ID != offerID {
			filtered = append(filtered, item)
		}
	}
	b.byModel[key] = filtered
}

func (b *OrderBook) updateCachedOffer(o Offer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(o.Model))
	if o.Status != OfferStatusActive {
		delete(b.byID, o.ID)
		list := b.byModel[key]
		filtered := list[:0]
		for _, item := range list {
			if item.ID != o.ID {
				filtered = append(filtered, item)
			}
		}
		b.byModel[key] = filtered
		return
	}
	b.byID[o.ID] = o
	list := b.byModel[key]
	replaced := false
	for i := range list {
		if list[i].ID == o.ID {
			list[i] = o
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, o)
	}
	sortOffersByPrice(list)
	b.byModel[key] = list
}

func classifyErrorCode(status int) string {
	switch status {
	case 401, 403:
		return "upstream_auth_failed"
	case 402:
		return "upstream_quota_exhausted"
	case 429:
		return "upstream_rate_limited"
	case 504:
		return "upstream_timeout"
	default:
		if status >= 500 {
			return "upstream_5xx"
		}
		return "upstream_error"
	}
}

func pruneRPM(ts []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-time.Minute)
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

func countRecentRPM(ts []time.Time, now time.Time) int {
	cutoff := now.Add(-time.Minute)
	n := 0
	for _, t := range ts {
		if t.After(cutoff) {
			n++
		}
	}
	return n
}
