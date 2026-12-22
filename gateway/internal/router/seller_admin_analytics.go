package router

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// adminAnalyticsFeedLimit is how many recent earnings per seller feed the
// per-offer sold totals. Seller totals come from the ledger and are exact;
// per-offer totals are exact only while a seller's feed is shorter than this.
const adminAnalyticsFeedLimit = sellermarket.MaxLedgerListLimit

const (
	adminAnalyticsMaxInFlight   = 2
	adminAnalyticsMaxOffers     = sellermarket.MaxAllOffersLimit
	adminAnalyticsMaxSellers    = 500
	adminAnalyticsLedgerWorkers = 8
	adminAnalyticsTimeout       = 20 * time.Second
)

type adminAnalyticsOffer struct {
	ID              string    `json:"id"`
	SellerAccountID string    `json:"seller_account_id"`
	ProviderID      string    `json:"provider_id"`
	Model           string    `json:"model"`
	Status          string    `json:"status"`
	Healthy         bool      `json:"healthy"`
	PricingMode     string    `json:"pricing_mode"`
	DiscountPercent float64   `json:"discount_percent"`
	CostMultiplier  float64   `json:"cost_multiplier"`
	CapDailyUSD     float64   `json:"cap_daily_usd"`
	TodaySpentUSD   float64   `json:"today_spent_usd"`
	LastErrorCode   string    `json:"last_error_code,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	SoldUSD         float64   `json:"sold_usd"`
	SoldRequests    int       `json:"sold_requests"`
	SoldPartial     bool      `json:"sold_partial"`
}

type adminAnalyticsSeller struct {
	SellerAccountID string  `json:"seller_account_id"`
	Track           string  `json:"track"`
	TrustLevel      *string `json:"trust_level"`
	Frozen          bool    `json:"frozen"`
	Offers          int     `json:"offers"`
	ActiveOffers    int     `json:"active_offers"`
	TotalEarnedUSD  float64 `json:"total_earned_usd"`
	PendingUSD      float64 `json:"pending_usd"`
	AvailableUSD    float64 `json:"available_usd"`
	PaidUSD         float64 `json:"paid_usd"`
	VoidedUSD       float64 `json:"voided_usd"`
	LedgerError     bool    `json:"ledger_error,omitempty"`
}

type adminAnalyticsModel struct {
	Model              string  `json:"model"`
	Offers             int     `json:"offers"`
	ActiveOffers       int     `json:"active_offers"`
	Sellers            int     `json:"sellers"`
	MinDiscountPercent float64 `json:"min_discount_percent"`
	AvgDiscountPercent float64 `json:"avg_discount_percent"`
	MaxDiscountPercent float64 `json:"max_discount_percent"`
	SoldUSD            float64 `json:"sold_usd"`
	SoldRequests       int     `json:"sold_requests"`
	// SoldPartial: some listing of this model has a partial sold total.
	SoldPartial bool `json:"sold_partial"`
}

// handleAdminSellerAnalytics is GET /admin/seller/analytics: every Earn
// listing with its discount, plus what has sold, per offer, model and
// seller. Operator-only; it never returns keys, fingerprints or last4.
func (s *Server) handleAdminSellerAnalytics(w http.ResponseWriter, r *http.Request) {
	sm, ok := s.adminSellerMarket(w, r, http.MethodGet)
	if !ok {
		return
	}
	if sm.analyticsInFlight.Add(1) > adminAnalyticsMaxInFlight {
		sm.analyticsInFlight.Add(-1)
		writeError(w, http.StatusServiceUnavailable, "server_error", "seller_analytics_busy", "Too many seller analytics requests in progress, try again shortly")
		return
	}
	defer sm.analyticsInFlight.Add(-1)

	ctx, cancel := context.WithTimeout(r.Context(), adminAnalyticsTimeout)
	defer cancel()
	offers, truncated, err := sm.Store.ListAllOffers(ctx, adminAnalyticsMaxOffers)
	if err != nil {
		if ctx.Err() != nil {
			writeError(w, http.StatusServiceUnavailable, "server_error", "seller_analytics_failed", "Seller analytics timed out or was cancelled")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "seller_analytics_failed", "Could not list seller offers")
		return
	}
	out, err := buildSellerAnalytics(ctx, sm, offers, truncated, s.now().UTC(), !s.sellerMarketplacePaused())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "seller_analytics_failed", "Seller analytics timed out or was cancelled")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func buildSellerAnalytics(ctx context.Context, sm *SellerMarket, offers []sellermarket.Offer, offersTruncated bool, now time.Time, enabled bool) (map[string]any, error) {
	return buildSellerAnalyticsWithSellerCap(ctx, sm, offers, offersTruncated, adminAnalyticsMaxSellers, now, enabled)
}

func buildSellerAnalyticsWithSellerCap(ctx context.Context, sm *SellerMarket, offers []sellermarket.Offer, offersTruncated bool, maxSellers int, now time.Time, enabled bool) (map[string]any, error) {
	day := now.Format(time.DateOnly)
	rows := make([]adminAnalyticsOffer, 0, len(offers))
	idx := map[string]int{}
	sellers := map[string]*adminAnalyticsSeller{}
	byStatus := map[string]int{}
	for _, o := range offers {
		spent := o.DailySpentCredits
		if o.DailySpentDay != day {
			spent = 0
		}
		bps := o.EffectiveCostBps()
		idx[o.ID] = len(rows)
		rows = append(rows, adminAnalyticsOffer{
			ID: o.ID, SellerAccountID: o.SellerAccountID, ProviderID: o.ProviderID, Model: o.Model,
			Status: o.Status, Healthy: o.Healthy, PricingMode: o.PricingMode,
			DiscountPercent: float64(sellermarket.BpsDenominator-bps) / 100, CostMultiplier: bpsFactor(bps),
			CapDailyUSD: creditsUSD(o.CapDailyCredits), TodaySpentUSD: creditsUSD(spent),
			LastErrorCode: o.LastErrorCode, CreatedAt: o.CreatedAt,
		})
		byStatus[o.Status]++
		sl := sellers[o.SellerAccountID]
		if sl == nil {
			sl = &adminAnalyticsSeller{SellerAccountID: o.SellerAccountID}
			sellers[o.SellerAccountID] = sl
		}
		sl.Offers++
		if o.Status == sellermarket.OfferStatusActive {
			sl.ActiveOffers++
		}
	}

	// The ledger knows sellers that have no offer left; include them so
	// past sales stay visible.
	ledgerOK := true
	accountPopulated := make(map[string]bool)
	if accts, err := sm.Ledger.Accounts(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.Warn("seller analytics ledger accounts failed", "error", err)
		ledgerOK = false
	} else {
		for _, a := range accts {
			sl := sellers[a.SellerAccountID]
			if sl == nil {
				sl = &adminAnalyticsSeller{SellerAccountID: a.SellerAccountID}
				sellers[a.SellerAccountID] = sl
			}
			sl.Track, sl.TrustLevel, sl.Frozen = a.Track, a.TrustLevel, a.Frozen
			accountPopulated[a.SellerAccountID] = true
		}
	}

	// Prioritize sellers with listings first, then cap to maxSellers so ledger
	// Summary fan-out and response cardinality stay strictly bounded.
	ids := make([]string, 0, len(sellers))
	for id := range sellers {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := sellers[ids[i]], sellers[ids[j]]
		if (a.Offers > 0) != (b.Offers > 0) {
			return a.Offers > 0
		}
		if a.Offers != b.Offers {
			return a.Offers > b.Offers
		}
		return ids[i] < ids[j]
	})
	sellersTruncated := false
	if maxSellers > 0 && len(ids) > maxSellers {
		ids = ids[:maxSellers]
		sellersTruncated = true
	}

	// Fixed worker pool (<= adminAnalyticsLedgerWorkers) under the handler
	// deadline bounds both concurrency and goroutine count.
	sums := make([]*sellermarket.LedgerSummary, len(ids))
	workers := min(adminAnalyticsLedgerWorkers, len(ids))
	if workers > 0 {
		var next atomic.Int64
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					if ctx.Err() != nil {
						return
					}
					i := int(next.Add(1) - 1)
					if i >= len(ids) {
						return
					}
					if sum, err := sm.Ledger.Summary(ctx, ids[i], adminAnalyticsFeedLimit); err == nil {
						sums[i] = &sum
					} else if ctx.Err() != nil {
						return
					}
				}
			}()
		}
		wg.Wait()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var earned, pending, available, paid, voided int64
	partialSellers := map[string]bool{}
	summarized := make(map[string]bool, len(ids))
	soldCredits := make([]int64, len(rows))
	sellerList := make([]adminAnalyticsSeller, 0, len(ids))
	summaryErrors := 0
	for i, id := range ids {
		summarized[id] = true
		sl := sellers[id]
		sum := sums[i]
		if sum == nil {
			summaryErrors++
			sl.LedgerError = true
			ledgerOK = false
			partialSellers[id] = true
		} else {
			if !accountPopulated[id] {
				sl.Track, sl.TrustLevel, sl.Frozen = sum.Track, sum.TrustLevel, sum.Frozen
			}
			sl.TotalEarnedUSD, sl.PendingUSD = creditsUSD(sum.TotalEarned), creditsUSD(sum.PendingCredits)
			sl.AvailableUSD, sl.PaidUSD, sl.VoidedUSD = creditsUSD(sum.AvailableCredits), creditsUSD(sum.PaidCredits), creditsUSD(sum.VoidedCredits)
			earned += sum.TotalEarned
			pending += sum.PendingCredits
			available += sum.AvailableCredits
			paid += sum.PaidCredits
			voided += sum.VoidedCredits
			var feedEarned int64
			for _, e := range sum.RecentEarnings {
				feedEarned += e.AmountCredits
				if j, ok := idx[e.OfferID]; ok {
					soldCredits[j] += e.AmountCredits
					rows[j].SoldRequests++
				}
			}
			if len(sum.RecentEarnings) >= adminAnalyticsFeedLimit || feedEarned < sum.TotalEarned {
				partialSellers[id] = true
			}
		}
		sellerList = append(sellerList, *sl)
	}
	if summaryErrors > 0 {
		slog.Warn("seller analytics ledger summaries incomplete", "failed_sellers", summaryErrors, "total_sellers", len(ids))
	}
	for j := range rows {
		rows[j].SoldPartial = partialSellers[rows[j].SellerAccountID] || !summarized[rows[j].SellerAccountID]
		rows[j].SoldUSD = creditsUSD(soldCredits[j])
	}
	sort.Slice(sellerList, func(i, j int) bool {
		if sellerList[i].TotalEarnedUSD != sellerList[j].TotalEarnedUSD {
			return sellerList[i].TotalEarnedUSD > sellerList[j].TotalEarnedUSD
		}
		return sellerList[i].SellerAccountID < sellerList[j].SellerAccountID
	})

	models := map[string]*adminAnalyticsModel{}
	modelSellers := map[string]map[string]bool{}
	var active, healthyActive, offersWithSales int
	var attributed int64
	modelCredits := map[string]int64{}
	var activeDiscountSum float64
	for j, o := range rows {
		modelCredits[o.Model] += soldCredits[j]
		m := models[o.Model]
		if m == nil {
			m = &adminAnalyticsModel{Model: o.Model, MinDiscountPercent: o.DiscountPercent, MaxDiscountPercent: o.DiscountPercent}
			models[o.Model] = m
			modelSellers[o.Model] = map[string]bool{}
		}
		m.Offers++
		m.AvgDiscountPercent += o.DiscountPercent
		m.MinDiscountPercent = min(m.MinDiscountPercent, o.DiscountPercent)
		m.MaxDiscountPercent = max(m.MaxDiscountPercent, o.DiscountPercent)
		m.SoldRequests += o.SoldRequests
		m.SoldPartial = m.SoldPartial || o.SoldPartial
		modelSellers[o.Model][o.SellerAccountID] = true
		if o.Status == sellermarket.OfferStatusActive {
			m.ActiveOffers++
			active++
			activeDiscountSum += o.DiscountPercent
			if o.Healthy {
				healthyActive++
			}
		}
		if o.SoldRequests > 0 {
			offersWithSales++
		}
		attributed += soldCredits[j]
	}
	modelList := make([]adminAnalyticsModel, 0, len(models))
	for name, m := range models {
		m.AvgDiscountPercent /= float64(m.Offers)
		m.Sellers = len(modelSellers[name])
		m.SoldUSD = creditsUSD(modelCredits[name])
		modelList = append(modelList, *m)
	}
	sort.Slice(modelList, func(i, j int) bool {
		if modelList[i].SoldUSD != modelList[j].SoldUSD {
			return modelList[i].SoldUSD > modelList[j].SoldUSD
		}
		if modelList[i].Offers != modelList[j].Offers {
			return modelList[i].Offers > modelList[j].Offers
		}
		return modelList[i].Model < modelList[j].Model
	})

	var avgActiveDiscount float64
	if active > 0 {
		avgActiveDiscount = activeDiscountSum / float64(active)
	}
	sellersWithSales := 0
	for _, sl := range sellerList {
		if sl.TotalEarnedUSD > 0 {
			sellersWithSales++
		}
	}
	return map[string]any{
		"generated_at":        now.Format(time.RFC3339),
		"marketplace_enabled": enabled,
		"ledger_ok":           ledgerOK,
		"totals": map[string]any{
			"sellers": len(sellerList), "sellers_with_sales": sellersWithSales,
			"offers": len(rows), "offers_by_status": byStatus, "active_offers": active, "healthy_active_offers": healthyActive,
			"offers_with_sales": offersWithSales, "avg_active_discount_percent": avgActiveDiscount,
			"seller_earned_usd": creditsUSD(earned), "pending_usd": creditsUSD(pending), "available_usd": creditsUSD(available),
			"paid_usd": creditsUSD(paid), "voided_usd": creditsUSD(voided),
			// Per-listing and per-model sold figures come from each seller's
			// recent feed. sold_partial says some are cut short;
			// unattributed_sold_usd is seller earnings not in any listing row
			// (older than the feed, or from a deleted listing).
			"sold_partial": len(partialSellers) > 0 || offersTruncated || sellersTruncated, "offers_truncated": offersTruncated, "sellers_truncated": sellersTruncated, "unattributed_sold_usd": creditsUSD(max(earned-attributed, 0)),
		},
		"models":  modelList,
		"offers":  rows,
		"sellers": sellerList,
	}, nil
}
