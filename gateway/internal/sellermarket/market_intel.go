package sellermarket

import (
	"math"
	"slices"
	"strings"
	"time"
)

const (
	CompetitionBandNone   = "none"
	CompetitionBandLow    = "low"
	CompetitionBandActive = "active"

	// marketPrivacyThreshold is the minimum number of distinct eligible sellers
	// on a model before BestDiscountPercent is reported as an exact integer.
	// Below this threshold (1-2 sellers), BestDiscountPercent is bucketed to
	// the nearest 5% increment so a lone seller's exact price is never leaked.
	marketPrivacyThreshold = 3
	marketPrivacyBucketPct = 5

	// Memory bounds for in-memory daily demand tracking per gateway instance.
	maxDemandSellers         = 10000
	maxDemandModelsPerSeller = 100
)

// ModelMarketSummary is a non-supply-disclosing price snapshot for one model.
// It never exposes individual seller identities or exact offer/seller counts.
type ModelMarketSummary struct {
	ModelID             string `json:"model_id"`
	BestDiscountPercent int    `json:"best_discount_percent"`
	CompetitionBand     string `json:"competition_band"`
}

// ModelDemand summarizes one seller's routing opportunities for one model on
// the current UTC day (in-memory per gateway instance).
type ModelDemand struct {
	Model              string   `json:"model"`
	RequestsWon        int64    `json:"requests_won"`
	SkippedPrice       int64    `json:"skipped_price"`
	SkippedBackoff     int64    `json:"skipped_backoff"`
	SkippedCap         int64    `json:"skipped_cap"`
	SkippedConcurrency int64    `json:"skipped_concurrency"`
	WinRatePct         *float64 `json:"win_rate_pct"`
}

type modelDemandCounters struct {
	model              string
	requestsWon        int64
	skippedPrice       int64
	skippedBackoff     int64
	skippedCap         int64
	skippedConcurrency int64
}

func bucketDiscountPct(pct, minDiscount, maxDiscount int) int {
	bucketed := int(math.Round(float64(pct)/float64(marketPrivacyBucketPct))) * marketPrivacyBucketPct
	return min(max(bucketed, minDiscount), maxDiscount)
}

func clampIntRange(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	return min(max(v, lo), hi)
}

// MarketSummary returns a non-supply-disclosing per-model summary of the
// deepest active eligible discount on the order book, clamped to
// [minDiscount, maxDiscount]. Models with 0 eligible offers are omitted.
func (b *OrderBook) MarketSummary(minDiscount, maxDiscount int) map[string]ModelMarketSummary {
	out := map[string]ModelMarketSummary{}
	if b == nil {
		return out
	}
	lo := clampIntRange(minDiscount, MinDiscountPercent, MaxDiscountPercent)
	hi := clampIntRange(maxDiscount, lo, MaxDiscountPercent)
	b.mu.RLock()
	defer b.mu.RUnlock()
	now := b.now().UTC()

	for _, offers := range b.byModel {
		var canonicalModel string
		sellers := map[string]struct{}{}
		bestCostBps := BpsDenominator + 1
		for _, o := range offers {
			if !b.eligibleLocked(o, now) {
				continue
			}
			if canonicalModel == "" {
				canonicalModel = o.Model
			}
			sellers[o.SellerAccountID] = struct{}{}
			if c := o.EffectiveCostBps(); c < bestCostBps {
				bestCostBps = c
			}
		}
		n := len(sellers)
		if n == 0 || canonicalModel == "" {
			continue
		}
		rawPct := int(math.Round(float64(BpsDenominator-bestCostBps) / 100.0))
		pct := clampIntRange(rawPct, lo, hi)
		band := CompetitionBandActive
		if n < marketPrivacyThreshold {
			band = CompetitionBandLow
			pct = bucketDiscountPct(pct, lo, hi)
		}
		out[canonicalModel] = ModelMarketSummary{
			ModelID:             canonicalModel,
			BestDiscountPercent: pct,
			CompetitionBand:     band,
		}
	}
	return out
}

// MatchBestDiscount resolves the target discount percent for match_best using
// the same privacy-floored MarketSummary calculation so match_best cannot act
// as an oracle to extract a lone seller's exact non-bucketed discount.
func (b *OrderBook) MatchBestDiscount(model string, minDiscount, maxDiscount, fallback int) int {
	lo := clampIntRange(minDiscount, MinDiscountPercent, MaxDiscountPercent)
	hi := clampIntRange(maxDiscount, lo, MaxDiscountPercent)
	fb := clampIntRange(fallback, lo, hi)
	if b == nil || strings.TrimSpace(model) == "" {
		return fb
	}
	summary := b.MarketSummary(lo, hi)
	target := modelKey(model)
	for k, s := range summary {
		if modelKey(k) == target {
			return clampIntRange(s.BestDiscountPercent, lo, hi)
		}
	}
	return fb
}

type skipReason int

const (
	skipNone skipReason = iota
	skipPrice
	skipBackoff
	skipCap
	skipConcurrency
)

// classifyOfferReasonLocked returns why an active offer did not win a request.
// b.mu must be held.
func (b *OrderBook) classifyOfferReasonLocked(o Offer, now time.Time, hasWinner bool) skipReason {
	if o.Status != OfferStatusActive || o.RouteKind != RouteKindOpenAI {
		return skipNone
	}
	if b.wallet[o.SellerAccountID].address == "" {
		return skipNone
	}
	if b.policy.Source != nil {
		a, ok := b.accountLocked(o.SellerAccountID)
		if !ok || (!b.policy.SelfServe && a.Track != SellerTrackPartner) {
			return skipNone
		}
		if a.Track != SellerTrackPartner && b.policy.Ceiling != nil {
			if c := b.policy.Ceiling(a.Level()); c > 0 {
				if b.groupSpentLocked(o.KeyFingerprint, now) >= c {
					return skipCap
				}
				if b.groupIn[o.KeyFingerprint] >= defaultCappedConcurrency {
					return skipConcurrency
				}
			}
		}
	}
	if !o.BackoffUntil.IsZero() && now.Before(o.BackoffUntil) {
		return skipBackoff
	}
	if o.RemainingDailyCapCredits(now.Format(time.DateOnly)) == 0 {
		return skipCap
	}
	if b.inFlight[o.ID] >= effectiveConcurrencyCap(o, now) {
		return skipConcurrency
	}
	if o.RPMCap > 0 && countRecent(b.rpm[o.ID], now) >= o.RPMCap {
		return skipConcurrency
	}
	if hasWinner {
		return skipPrice
	}
	return skipNone
}

// RecordRoutingOutcome records one routing decision across all active offers
// matching modelKeys for the current UTC day. winnerOfferID is "" when no
// seller offer served the request (in which case only ineligible reasons such
// as backoff/cap/concurrency are recorded, never skipped_price).
func (b *OrderBook) RecordRoutingOutcome(modelKeys []string, excludeSellerAccountID, winnerOfferID string) {
	if b == nil || len(modelKeys) == 0 {
		return
	}
	// Fast path under RLock: skip write lock when no offers exist for these models.
	b.mu.RLock()
	hasOffers := false
	for _, mk := range modelKeys {
		if len(b.byModel[modelKey(mk)]) > 0 {
			hasOffers = true
			break
		}
	}
	b.mu.RUnlock()
	if !hasOffers {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now().UTC()
	day := now.Format(time.DateOnly)
	if b.demandDay != day {
		b.demand = map[string]map[string]*modelDemandCounters{}
		b.demandDay = day
	}
	if b.demand == nil {
		b.demand = map[string]map[string]*modelDemandCounters{}
	}

	hasWinner := winnerOfferID != ""
	seenOffers := map[string]struct{}{}
	// Track best outcome per (seller, model) for this single request so a
	// seller with multiple offers on one model is counted once per request.
	type sellerModelKey struct{ seller, model string }
	type decision struct {
		canonical string
		won       bool
		reason    skipReason
	}
	perSellerModel := map[sellerModelKey]decision{}

	for _, mk := range modelKeys {
		for _, o := range b.byModel[modelKey(mk)] {
			if _, dup := seenOffers[o.ID]; dup {
				continue
			}
			seenOffers[o.ID] = struct{}{}
			if excludeSellerAccountID != "" && o.SellerAccountID == excludeSellerAccountID {
				continue
			}
			k := sellerModelKey{seller: o.SellerAccountID, model: modelKey(o.Model)}
			cur := perSellerModel[k]
			if cur.canonical == "" {
				cur.canonical = o.Model
			}
			if hasWinner && o.ID == winnerOfferID {
				cur.won = true
				cur.reason = skipNone
				perSellerModel[k] = cur
				continue
			}
			if cur.won {
				continue
			}
			r := b.classifyOfferReasonLocked(o, now, hasWinner)
			// Prefer skipPrice over backoff/cap/concurrency if the seller had
			// at least one eligible offer that simply lost on price.
			if r != skipNone && (cur.reason == skipNone || r == skipPrice) {
				cur.reason = r
				perSellerModel[k] = cur
			}
		}
	}

	for k, d := range perSellerModel {
		if !d.won && d.reason == skipNone {
			continue
		}
		byM, ok := b.demand[k.seller]
		if !ok {
			if len(b.demand) >= maxDemandSellers {
				continue
			}
			byM = map[string]*modelDemandCounters{}
			b.demand[k.seller] = byM
		}
		c, ok := byM[k.model]
		if !ok {
			if len(byM) >= maxDemandModelsPerSeller {
				continue
			}
			c = &modelDemandCounters{model: d.canonical}
			byM[k.model] = c
		}
		if d.won {
			c.requestsWon++
			continue
		}
		switch d.reason {
		case skipPrice:
			c.skippedPrice++
		case skipBackoff:
			c.skippedBackoff++
		case skipCap:
			c.skippedCap++
		case skipConcurrency:
			c.skippedConcurrency++
		}
	}
}

// SellerDemand returns per-model routing demand and win-rate signals for
// sellerAccountID on the current UTC day. Strictly scoped to sellerAccountID.
func (b *OrderBook) SellerDemand(sellerAccountID string) []ModelDemand {
	if b == nil || strings.TrimSpace(sellerAccountID) == "" {
		return []ModelDemand{}
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	day := b.now().UTC().Format(time.DateOnly)
	if b.demandDay != day {
		return []ModelDemand{}
	}
	byM := b.demand[sellerAccountID]
	if len(byM) == 0 {
		return []ModelDemand{}
	}
	out := make([]ModelDemand, 0, len(byM))
	for _, c := range byM {
		total := c.requestsWon + c.skippedPrice + c.skippedBackoff + c.skippedCap + c.skippedConcurrency
		var winRate *float64
		if total > 0 {
			pct := math.Round(float64(c.requestsWon)*1000.0/float64(total)) / 10.0
			winRate = &pct
		}
		out = append(out, ModelDemand{
			Model:              c.model,
			RequestsWon:        c.requestsWon,
			SkippedPrice:       c.skippedPrice,
			SkippedBackoff:     c.skippedBackoff,
			SkippedCap:         c.skippedCap,
			SkippedConcurrency: c.skippedConcurrency,
			WinRatePct:         winRate,
		})
	}
	slices.SortFunc(out, func(a, c ModelDemand) int {
		if a.RequestsWon != c.RequestsWon {
			if a.RequestsWon > c.RequestsWon {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Model, c.Model)
	})
	return out
}
