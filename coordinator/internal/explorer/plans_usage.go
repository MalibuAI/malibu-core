// Read-only invariant per SPEC-007 section 3.1 (the explorer MUST be read-only); mutating queries MUST NOT be added to this file.
package explorer

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Plan usage export for operator reporting: one row per plan purchase and one
// row per purchase, UTC day, model and plan-coverage flag with token totals.
//
// The export is anonymous: "sub" is a number assigned per response, never an
// account or charge id, and nothing else identifies the buyer.
//
// Purchases:
//   - Unlimited: each plan_fee_charges row, over [period_start_ms,
//     period_end_ms). Revoked charges are left out: their fee was refunded or
//     converted to PAYG, and their period grants no entitlement.
//   - Starter/Builder/Pro/Max: each subscribe, upgrade or renew row in
//     plan_events. plan_subscriptions keeps only the latest state per
//     account, so each purchase's period is replayed with SubscribePlan's
//     rules (30 days; a same-tier renew extends a live expiry by 30 days,
//     capped at 60 days from the renewal) and ends early at the account's
//     next purchase, so periods of one account never overlap.
//
// Usage is routed_billing_charges within each purchase's period, grouped by
// UTC day of charged_at, normalized model and unlimited_applied:
//   - Unlimited counts the account's rows of every funding; consumers keep
//     only unlimited_applied = 1.
//   - Credit plans count rows with unlimited_applied = 0 only, so a request an
//     overlapping Unlimited plan covered is never also counted for a credit plan.
//   - gross_credits sums prepaid-funded rows only (before promo): the daily
//     allowance is free, so its rows add tokens but no revenue.
//
// Only purchases whose period ends inside the last plansUsageWindowDays are
// exported, and at most plansUsageMaxPurchases of them (newest first).

const (
	plansUsageWindowDays   = 120
	plansUsageMaxPurchases = 5000
	planPeriod             = 30 * 24 * time.Hour
	planMaxExpiryHorizon   = 60 * 24 * time.Hour
	plansUsageSecondLayout = "2006-01-02T15:04:05"
)

type planPurchase struct {
	account string
	plan    string
	price   int64
	start   time.Time
	end     time.Time
}

// PlansUsage returns the anonymous plan usage export.
func (Store) PlansUsage(ctx context.Context, q ReadDB, now time.Time) (map[string]any, error) {
	now = now.UTC()
	since := now.Add(-plansUsageWindowDays * 24 * time.Hour)

	purchases, err := unlimitedPurchases(ctx, q, since)
	if err != nil {
		return nil, err
	}
	credit, err := creditPlanPurchases(ctx, q, since)
	if err != nil {
		return nil, err
	}
	purchases = append(purchases, credit...)
	// Newest first for the cap, then a stable order so sub numbers do not
	// depend on map or row order.
	sort.SliceStable(purchases, func(i, j int) bool {
		if !purchases[i].start.Equal(purchases[j].start) {
			return purchases[i].start.After(purchases[j].start)
		}
		return purchases[i].plan < purchases[j].plan
	})
	truncated := len(purchases) > plansUsageMaxPurchases
	if truncated {
		purchases = purchases[:plansUsageMaxPurchases]
	}
	sort.SliceStable(purchases, func(i, j int) bool { return purchases[i].start.Before(purchases[j].start) })

	subs := make([]map[string]any, 0, len(purchases))
	usage := make([]map[string]any, 0)
	for i, p := range purchases {
		sub := i + 1
		subs = append(subs, map[string]any{
			"sub":           sub,
			"plan":          p.plan,
			"price_credits": p.price,
			"start_utc":     p.start.Format(time.RFC3339),
			"end_utc":       p.end.Format(time.RFC3339),
		})
		end := p.end
		if end.After(now) {
			end = now
		}
		if !end.After(p.start) {
			continue
		}
		coverage := ""
		if p.plan != "unlimited" {
			coverage = " AND unlimited_applied = 0"
		}
		// The (account_id, funding, day) index bounds the scan; day is the
		// admission day, which can be the day before charged_at, hence the
		// one-day slack. charged_at is RFC3339Nano UTC: compared on its
		// first 19 characters, a purchase boundary resolves to the second.
		rows, err := queryMaps(ctx, q, `
			SELECT substr(charged_at, 1, 10) AS day,
			       COALESCE(NULLIF(normalized_model, ''), model) AS model,
			       unlimited_applied,
			       COUNT(*) AS requests,
			       COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens,
			       COALESCE(SUM(cached_prompt_tokens), 0) AS cached_prompt_tokens,
			       COALESCE(SUM(completion_tokens), 0) AS completion_tokens,
			       COALESCE(SUM(CASE WHEN funding = 'prepaid' THEN gross_credits ELSE 0 END), 0) AS gross_credits
			FROM routed_billing_charges
			WHERE account_id = ? AND funding IN ('prepaid', 'allowance')
			  AND day >= ? AND day <= ?
			  AND substr(charged_at, 1, 19) >= ? AND substr(charged_at, 1, 19) < ?`+coverage+`
			GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`,
			p.account,
			p.start.Add(-24*time.Hour).Format("2006-01-02"), end.Format("2006-01-02"),
			p.start.Format(plansUsageSecondLayout), end.Format(plansUsageSecondLayout))
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			r["sub"] = sub
			usage = append(usage, r)
		}
	}

	return map[string]any{
		"generated_at":  now.Format(time.RFC3339),
		"window_days":   plansUsageWindowDays,
		"truncated":     truncated,
		"subscriptions": subs,
		"usage":         usage,
	}, nil
}

func unlimitedPurchases(ctx context.Context, q ReadDB, since time.Time) ([]planPurchase, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT c.account_id, c.price_credits, c.period_start_ms, c.period_end_ms
		FROM plan_fee_charges c
		WHERE c.period_end_ms > ?
		  AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = c.id)
		ORDER BY c.id`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []planPurchase
	for rows.Next() {
		var p planPurchase
		var startMs, endMs int64
		if err := rows.Scan(&p.account, &p.price, &startMs, &endMs); err != nil {
			return nil, err
		}
		p.plan = "unlimited"
		p.start = time.UnixMilli(startMs).UTC()
		p.end = time.UnixMilli(endMs).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

func creditPlanPurchases(ctx context.Context, q ReadDB, since time.Time) ([]planPurchase, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT account_id, event_type, tier, price_credits, created_at_utc
		FROM plan_events
		WHERE event_type IN ('subscribe', 'upgrade', 'renew')
		ORDER BY account_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type event struct {
		account, kind, tier string
		price               int64
		at                  time.Time
	}
	byAccount := map[string][]event{}
	var order []string
	for rows.Next() {
		var e event
		var at string
		if err := rows.Scan(&e.account, &e.kind, &e.tier, &e.price, &at); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(at))
		if err != nil {
			continue
		}
		e.at = t.UTC()
		if _, ok := byAccount[e.account]; !ok {
			order = append(order, e.account)
		}
		byAccount[e.account] = append(byAccount[e.account], e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []planPurchase
	for _, account := range order {
		events := byAccount[account]
		var expiry time.Time
		for i, e := range events {
			// Replays SubscribePlan: a renew of a live plan extends its expiry,
			// capped at planMaxExpiryHorizon from the renewal; anything else
			// runs planPeriod from the purchase.
			next := e.at.Add(planPeriod)
			if e.kind == "renew" && expiry.After(e.at) {
				next = expiry.Add(planPeriod)
				if limit := e.at.Add(planMaxExpiryHorizon); next.After(limit) {
					next = limit
				}
			}
			expiry = next
			end := expiry
			if i+1 < len(events) && events[i+1].at.Before(end) {
				end = events[i+1].at
			}
			if !end.After(e.at) || !end.After(since) {
				continue
			}
			out = append(out, planPurchase{account: account, plan: e.tier, price: e.price, start: e.at, end: end})
		}
	}
	return out, nil
}

func (h *Handler) handlePlansUsage(ctx context.Context, w http.ResponseWriter) {
	body, err := h.store.PlansUsage(ctx, h.db, time.Now())
	if err != nil {
		writeExplorerStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}
