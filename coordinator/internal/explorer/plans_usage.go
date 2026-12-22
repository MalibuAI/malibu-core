// Read-only invariant per SPEC-007 section 3.1 (the explorer MUST be read-only); mutating queries MUST NOT be added to this file.
package explorer

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// Plan usage export for operator reporting: one row per plan purchase and one
// row per purchase, UTC day, model and plan-coverage flag with token totals.
//
// The export carries no buyer identifiers: "sub" is a number assigned per
// response, never an account or charge id. It is not anonymized against
// correlation: exact purchase times and per-day usage could be matched to an
// account by someone who already knows that account's activity. That is
// accepted because the endpoint is behind the explorer operator bearer, the
// same audience that /sales already shows account ids to.
//
// Each purchase has two windows:
//   - period_end_utc: the end of the period the price paid for, so a fee can
//     be spread over it.
//   - end_utc: when the purchase stopped being the account's plan: its period
//     end, or the start of the account's next purchase of the same family
//     (Unlimited, or Starter-Max) if that is earlier. One account's [start_utc,
//     end_utc) windows of a family never overlap, so no usage row is counted
//     for two purchases.
//
// Purchases:
//   - Unlimited: each plan_fee_charges row. Revoked charges are left out:
//     their fee was refunded or converted to PAYG, and they grant no
//     entitlement. Entitlement goes to the latest-starting charge that covers
//     the moment, so a charge's window ends at the next charge's start.
//   - Starter/Builder/Pro/Max: each subscribe, upgrade or renew row in
//     plan_events. plan_subscriptions keeps only the latest state per
//     account, so earlier purchases' periods are replayed with SubscribePlan's
//     rules (30 days; a same-tier renew extends a live expiry by 30 days,
//     capped at 60 days from the renewal; a test checks the replay against
//     SubscribePlan), and the latest takes plan_subscriptions.expires_at_utc.
//     A cancel event only turns off auto-renew and the plan runs to its
//     expiry, so it does not end a window.
//
// Usage is routed_billing_charges within each purchase's [start_utc, end_utc),
// grouped by UTC day of charged_at, normalized model and unlimited_applied:
//   - Unlimited counts the account's rows of every funding; consumers keep
//     only unlimited_applied = 1.
//   - Credit plans count rows with unlimited_applied = 0 only, so a request an
//     Unlimited plan covered is never also counted for a credit plan.
//   - gross_credits sums prepaid-funded rows only (before promo);
//     net_cash_credits subtracts promo_credit_charges per charge so promo-funded
//     usage is not counted as cash revenue. The daily allowance is free, so its
//     rows add tokens but no revenue.
//
// Only purchases whose window ends inside the last plansUsageWindowDays are
// exported, at most plansUsageMaxPurchases of them (newest first), and the
// usage of all of them is read in one query.

const (
	plansUsageWindowDays   = 120
	planPeriod             = 30 * 24 * time.Hour
	planMaxExpiryHorizon   = 60 * 24 * time.Hour
	plansUsageSecondLayout = "2006-01-02T15:04:05"
)

// plansUsageSQL reads every window's usage in one read snapshot by partitioning
// each [start_utc, end_utc) window into:
//   - whole UTC days from routed_charge_daily_rollup (idx_rcdr_account_day),
//   - whole UTC hours on boundary days from routed_charge_hourly_rollup (idx_rchr_account_hour),
//   - at most two partial boundary hours from routed_billing_charges via
//     idx_routed_charges_account_charged_at (account_id, charged_at), avoiding
//     full-day scans on heavy accounts and skipping promo_credit_charges probes
//     for non-prepaid or zero-gross rows. When end_utc is clamped to now, the
//     current hour is read from the rollup minus any rows with charged_at >= now.
//
// Any undrained rows in routed_charge_promo_pending (from raw SQL inserts or a
// rolled-back binary) are materialized once and applied to the rollup branches;
// in steady state routed_charge_promo_pending is empty.
//
// promo_credit_charges enforces UNIQUE(account_id, request_id, source_type),
// so the raw branch LEFT JOIN is at most 1:1 and cannot fan out rows.
const plansUsageSQL = `
	WITH
	dw AS (
		SELECT json_extract(value, '$.s') AS sub,
		       json_extract(value, '$.a') AS account_id,
		       json_extract(value, '$.c') AS credit,
		       json_extract(value, '$.l') AS lo,
		       json_extract(value, '$.h') AS hi
		FROM json_each(?)
	),
	hw AS (
		SELECT json_extract(value, '$.s') AS sub,
		       json_extract(value, '$.a') AS account_id,
		       json_extract(value, '$.c') AS credit,
		       json_extract(value, '$.l') AS lo,
		       json_extract(value, '$.h') AS hi
		FROM json_each(?)
	),
	rw AS (
		SELECT json_extract(value, '$.s') AS sub,
		       json_extract(value, '$.a') AS account_id,
		       json_extract(value, '$.c') AS credit,
		       json_extract(value, '$.l') AS lo,
		       json_extract(value, '$.h') AS hi,
		       json_extract(value, '$.g') AS sign
		FROM json_each(?)
	),
	pending AS MATERIALIZED (
		SELECT r.account_id AS account_id,
		       substr(r.charged_at, 1, 10) AS day_utc,
		       substr(r.charged_at, 1, 13) AS hour_utc,
		       COALESCE(NULLIF(r.normalized_model, ''), r.model) AS model,
		       r.unlimited_applied AS unlimited_applied,
		       pd.delta_promo AS delta_promo
		FROM routed_charge_promo_pending pd
		CROSS JOIN promo_credit_charges p ON p.id = pd.promo_id
		CROSS JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
		WHERE r.funding = 'prepaid'
		  AND r.charged_at >= ? AND r.charged_at < ?
	)
	SELECT sub, day, model, unlimited_applied,
	       SUM(requests) AS requests,
	       SUM(prompt_tokens) AS prompt_tokens,
	       SUM(cached_prompt_tokens) AS cached_prompt_tokens,
	       SUM(completion_tokens) AS completion_tokens,
	       SUM(gross_credits) AS gross_credits,
	       MAX(SUM(net_cash_credits), 0) AS net_cash_credits
	FROM (
		SELECT dw.sub AS sub,
		       d.day_utc AS day,
		       d.model AS model,
		       d.unlimited_applied AS unlimited_applied,
		       d.requests AS requests,
		       d.prompt_tokens AS prompt_tokens,
		       d.cached_prompt_tokens AS cached_prompt_tokens,
		       d.completion_tokens AS completion_tokens,
		       d.prepaid_gross_credits AS gross_credits,
		       d.prepaid_gross_credits - d.prepaid_promo_credits AS net_cash_credits
		FROM dw CROSS JOIN routed_charge_daily_rollup d
		WHERE d.account_id = dw.account_id
		  AND d.day_utc >= dw.lo AND d.day_utc < dw.hi
		  AND d.funding IN ('prepaid', 'allowance')
		  AND (dw.credit = 0 OR d.unlimited_applied = 0)
		UNION ALL
		SELECT dw.sub, pd.day_utc, pd.model, pd.unlimited_applied,
		       0, 0, 0, 0, 0, -pd.delta_promo
		FROM pending pd JOIN dw ON dw.account_id = pd.account_id
		WHERE pd.day_utc >= dw.lo AND pd.day_utc < dw.hi
		  AND (dw.credit = 0 OR pd.unlimited_applied = 0)
		UNION ALL
		SELECT hw.sub,
		       substr(h.hour_utc, 1, 10),
		       h.model,
		       h.unlimited_applied,
		       h.requests,
		       h.prompt_tokens,
		       h.cached_prompt_tokens,
		       h.completion_tokens,
		       h.prepaid_gross_credits,
		       h.prepaid_gross_credits - h.prepaid_promo_credits
		FROM hw CROSS JOIN routed_charge_hourly_rollup h
		WHERE h.account_id = hw.account_id
		  AND h.hour_utc >= hw.lo AND h.hour_utc < hw.hi
		  AND h.funding IN ('prepaid', 'allowance')
		  AND (hw.credit = 0 OR h.unlimited_applied = 0)
		UNION ALL
		SELECT hw.sub, pd.day_utc, pd.model, pd.unlimited_applied,
		       0, 0, 0, 0, 0, -pd.delta_promo
		FROM pending pd JOIN hw ON hw.account_id = pd.account_id
		WHERE pd.hour_utc >= hw.lo AND pd.hour_utc < hw.hi
		  AND (hw.credit = 0 OR pd.unlimited_applied = 0)
		UNION ALL
		SELECT rw.sub,
		       substr(c.charged_at, 1, 10),
		       COALESCE(NULLIF(c.normalized_model, ''), c.model),
		       c.unlimited_applied,
		       rw.sign,
		       rw.sign * c.prompt_tokens,
		       rw.sign * c.cached_prompt_tokens,
		       rw.sign * c.completion_tokens,
		       rw.sign * (CASE WHEN c.funding = 'prepaid' THEN c.gross_credits ELSE 0 END),
		       rw.sign * (CASE WHEN c.funding = 'prepaid' THEN MAX(c.gross_credits - COALESCE(p.promo_credits, 0), 0) ELSE 0 END)
		FROM rw CROSS JOIN routed_billing_charges c
		LEFT JOIN promo_credit_charges p
		  ON c.funding = 'prepaid' AND c.gross_credits > 0
		 AND p.account_id = c.account_id AND p.request_id = c.request_id AND p.source_type = 'routed'
		WHERE c.account_id = rw.account_id
		  AND c.charged_at >= rw.lo AND c.charged_at < rw.hi
		  AND c.funding IN ('prepaid', 'allowance')
		  AND (rw.credit = 0 OR c.unlimited_applied = 0)
	)
	GROUP BY 1, 2, 3, 4
	HAVING SUM(requests) > 0
	ORDER BY 1, 2, 3, 4`

type planUsageRange struct {
	Sub     int    `json:"s"`
	Account string `json:"a"`
	Credit  int    `json:"c"`
	Lo      string `json:"l"`
	Hi      string `json:"h"`
}

type planUsageRawRange struct {
	Sub     int    `json:"s"`
	Account string `json:"a"`
	Credit  int    `json:"c"`
	Lo      string `json:"l"`
	Hi      string `json:"h"`
	Sign    int    `json:"g"`
}

// appendPlanUsageWindow partitions [start, end) into whole-day rollup,
// whole-hour rollup, and partial boundary-hour raw ranges. Any boundary hour
// strictly before retainedFloor (when non-zero) falls back to a positive raw
// range so pruned hourly rows never produce missing usage or negative totals.
func appendPlanUsageWindow(daily, hourly *[]planUsageRange, raw *[]planUsageRawRange, sub int, account string, credit int, start, end time.Time, clampedToNow bool, retainedFloor ...time.Time) {
	var minRetained time.Time
	if len(retainedFloor) > 0 {
		minRetained = retainedFloor[0].UTC()
	}
	lo := start.UTC().Truncate(time.Second)
	hi := end.UTC().Truncate(time.Second)
	if !hi.After(lo) {
		return
	}
	dayStart := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
	hourStart := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
	}
	addTail := func(tLo, tHi time.Time, rightClamped bool) {
		if !tHi.After(tLo) {
			return
		}
		if !minRetained.IsZero() {
			if !tHi.After(minRetained) {
				*raw = append(*raw, planUsageRawRange{
					Sub: sub, Account: account, Credit: credit,
					Lo: tLo.Format(plansUsageSecondLayout), Hi: tHi.Format(plansUsageSecondLayout),
					Sign: 1,
				})
				return
			}
			if tLo.Before(minRetained) {
				*raw = append(*raw, planUsageRawRange{
					Sub: sub, Account: account, Credit: credit,
					Lo: tLo.Format(plansUsageSecondLayout), Hi: minRetained.Format(plansUsageSecondLayout),
					Sign: 1,
				})
				tLo = minRetained
			}
		}
		loFloor := hourStart(tLo)
		hiFloor := hourStart(tHi)
		if !hiFloor.After(loFloor) && (!rightClamped || tLo.After(loFloor)) {
			// Same hour (and not clamped to now): scan the sub-hour directly.
			*raw = append(*raw, planUsageRawRange{
				Sub: sub, Account: account, Credit: credit,
				Lo: tLo.Format(plansUsageSecondLayout), Hi: tHi.Format(plansUsageSecondLayout),
				Sign: 1,
			})
			return
		}
		hLo := loFloor
		if tLo.After(loFloor) {
			if tLo.Minute() < 30 && hiFloor.After(loFloor) {
				// Early in the hour: include the full hour from the rollup and
				// subtract the shorter [hourStart, tLo) prefix.
				*raw = append(*raw, planUsageRawRange{
					Sub: sub, Account: account, Credit: credit,
					Lo: loFloor.Format(plansUsageSecondLayout), Hi: tLo.Format(plansUsageSecondLayout),
					Sign: -1,
				})
			} else {
				hLo = loFloor.Add(time.Hour)
				*raw = append(*raw, planUsageRawRange{
					Sub: sub, Account: account, Credit: credit,
					Lo: tLo.Format(plansUsageSecondLayout), Hi: hLo.Format(plansUsageSecondLayout),
					Sign: 1,
				})
			}
		}
		hHi := hiFloor
		if tHi.After(hiFloor) {
			// Clamped to now or late in the hour: include the full hour from
			// the rollup and subtract [tHi, nextHour) (typically zero rows at now).
			if rightClamped || tHi.Minute() >= 30 {
				nextHour := hiFloor.Add(time.Hour)
				*raw = append(*raw, planUsageRawRange{
					Sub: sub, Account: account, Credit: credit,
					Lo: tHi.Format(plansUsageSecondLayout), Hi: nextHour.Format(plansUsageSecondLayout),
					Sign: -1,
				})
				hHi = nextHour
			} else {
				*raw = append(*raw, planUsageRawRange{
					Sub: sub, Account: account, Credit: credit,
					Lo: hiFloor.Format(plansUsageSecondLayout), Hi: tHi.Format(plansUsageSecondLayout),
					Sign: 1,
				})
			}
		}
		if hHi.After(hLo) {
			*hourly = append(*hourly, planUsageRange{
				Sub: sub, Account: account, Credit: credit,
				Lo: hLo.Format("2006-01-02T15"), Hi: hHi.Format("2006-01-02T15"),
			})
		}
	}

	dLo := dayStart(lo)
	if lo.After(dLo) {
		dLo = dLo.Add(24 * time.Hour)
	}
	dHi := dayStart(hi)
	if dHi.After(dLo) {
		*daily = append(*daily, planUsageRange{
			Sub: sub, Account: account, Credit: credit,
			Lo: dLo.Format("2006-01-02"), Hi: dHi.Format("2006-01-02"),
		})
		addTail(lo, dLo, false)
		addTail(dHi, hi, clampedToNow)
		return
	}
	addTail(lo, hi, clampedToNow)
}

// plansUsageMaxPurchases is a var so tests can exercise truncation; not
// configurable at runtime.
var plansUsageMaxPurchases = 5000

type planPurchase struct {
	account   string
	plan      string
	price     int64
	start     time.Time
	end       time.Time // window end (see above)
	periodEnd time.Time // paid period end
}

// PlansUsage returns the plan usage export.
func (Store) PlansUsage(ctx context.Context, q ReadDB, now time.Time) (map[string]any, error) {
	if db, ok := q.(*sql.DB); ok {
		// Pin readiness check, hourly retention floor, and usage reads to one
		// WAL snapshot so a concurrent force_rebuild reset cannot return 200 OK
		// over empty or partially backfilled rollups.
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		q = tx
	}
	if err := checkRoutedChargeRollupReady(ctx, q); err != nil {
		return nil, err
	}
	now = now.UTC()
	since := now.Add(-plansUsageWindowDays * 24 * time.Hour)
	var minHour string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE((SELECT MIN(hour_utc) FROM routed_charge_hourly_rollup), '')`).Scan(&minHour); err != nil {
		return nil, err
	}
	retainedFloor := now.Truncate(time.Hour).Add(2 * time.Hour)
	if len(minHour) >= 13 {
		if parsed, err := time.Parse("2006-01-02T15", minHour[:13]); err == nil {
			// Skip the earliest hour itself in case it was partially pruned,
			// and clamp to the retention horizon so a backdated insert cannot
			// defeat the fallback across a pruned gap.
			retainedFloor = parsed.UTC().Add(time.Hour)
			horizon := now.AddDate(0, 0, -billing.RoutedChargeHourlyRetentionDays).Truncate(time.Hour)
			if retainedFloor.Before(horizon) {
				retainedFloor = horizon
			}
		}
	}

	purchases, err := unlimitedPurchases(ctx, q, since)
	if err != nil {
		return nil, err
	}
	credit, skippedEvents, err := creditPlanPurchases(ctx, q, since)
	if err != nil {
		return nil, err
	}
	purchases = append(purchases, credit...)
	// Newest first for the cap, then oldest first so sub numbers follow start
	// order and do not depend on row order.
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
	dailyRanges := make([]planUsageRange, 0, len(purchases))
	hourlyRanges := make([]planUsageRange, 0, len(purchases)*2)
	rawRanges := make([]planUsageRawRange, 0, len(purchases)*2)
	for i, p := range purchases {
		sub := i + 1
		subs = append(subs, map[string]any{
			"sub":            sub,
			"plan":           p.plan,
			"price_credits":  p.price,
			"start_utc":      p.start.Format(time.RFC3339),
			"end_utc":        p.end.Format(time.RFC3339),
			"period_end_utc": p.periodEnd.Format(time.RFC3339),
		})
		end := p.end
		clampedToNow := false
		if !end.Before(now) {
			end = now
			clampedToNow = true
		}
		if !end.After(p.start) {
			continue
		}
		credit := 0
		if p.plan != "unlimited" {
			credit = 1
		}
		appendPlanUsageWindow(&dailyRanges, &hourlyRanges, &rawRanges, sub, p.account, credit, p.start, end, clampedToNow, retainedFloor)
	}

	usage := []map[string]any{}
	if len(dailyRanges) > 0 || len(hourlyRanges) > 0 || len(rawRanges) > 0 {
		minDay, maxDay := "", ""
		expandDay := func(lo, hi string) {
			if len(lo) >= 10 {
				d := lo[:10]
				if minDay == "" || d < minDay {
					minDay = d
				}
			}
			if len(hi) >= 10 {
				d := hi[:10]
				if maxDay == "" || d > maxDay {
					maxDay = d
				}
			}
		}
		for _, r := range dailyRanges {
			expandDay(r.Lo, r.Hi)
		}
		for _, r := range hourlyRanges {
			expandDay(r.Lo, r.Hi)
		}
		// maxDay + "T24" sorts after all RFC3339Nano timestamps on maxDay (through 23:59:59.999...Z).
		pendingHi := ""
		if maxDay != "" {
			pendingHi = maxDay + "T24"
		}
		dailyJSON, err := json.Marshal(dailyRanges)
		if err != nil {
			return nil, err
		}
		hourlyJSON, err := json.Marshal(hourlyRanges)
		if err != nil {
			return nil, err
		}
		rawJSON, err := json.Marshal(rawRanges)
		if err != nil {
			return nil, err
		}
		usage, err = queryMaps(ctx, q, plansUsageSQL, string(dailyJSON), string(hourlyJSON), string(rawJSON), minDay, pendingHi)
		if err != nil {
			return nil, err
		}
	}

	return map[string]any{
		"generated_at":   now.Format(time.RFC3339),
		"window_days":    plansUsageWindowDays,
		"truncated":      truncated,
		"skipped_events": skippedEvents,
		"subscriptions":  subs,
		"usage":          usage,
	}, nil
}

func unlimitedPurchases(ctx context.Context, q ReadDB, since time.Time) ([]planPurchase, error) {
	// A charge whose period ended before the window cannot end a later
	// charge's window, so the bound loses nothing.
	rows, err := q.QueryContext(ctx, `
		SELECT c.account_id, c.price_credits, c.period_start_ms, c.period_end_ms
		FROM plan_fee_charges c
		WHERE c.period_end_ms > ?
		  AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = c.id)
		ORDER BY c.account_id, c.period_start_ms, c.id`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []planPurchase
	for rows.Next() {
		var p planPurchase
		var startMs, endMs int64
		if err := rows.Scan(&p.account, &p.price, &startMs, &endMs); err != nil {
			return nil, err
		}
		p.plan = "unlimited"
		p.start = time.UnixMilli(startMs).UTC()
		p.periodEnd = time.UnixMilli(endMs).UTC()
		p.end = p.periodEnd
		all = append(all, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cutWindows(all, since), nil
}

func creditPlanPurchases(ctx context.Context, q ReadDB, since time.Time) ([]planPurchase, int, error) {
	// Rows stream in (account_id, id) order, the idx_plan_events_account
	// order, which is each account's purchase order. Only one account's events
	// are held at a time, so memory follows one account's history and the
	// output. Only accounts with a purchase since since - planMaxExpiryHorizon
	// are read: an account whose latest purchase is older has every window
	// ended before since (no expiry runs more than the horizon past its
	// purchase). Those accounts are read in full, so each renew chain is
	// replayed from its start.
	rows, err := q.QueryContext(ctx, `
		SELECT e.account_id, e.event_type, e.tier, e.price_credits, e.created_at_utc,
		       COALESCE(s.expires_at_utc, '')
		FROM plan_events e
		LEFT JOIN plan_subscriptions s ON s.account_id = e.account_id
		WHERE e.event_type IN ('subscribe', 'upgrade', 'renew')
		  AND e.account_id IN (
		      SELECT account_id FROM plan_events
		      WHERE event_type IN ('subscribe', 'upgrade', 'renew') AND created_at_utc >= ?)
		ORDER BY e.account_id, e.id`, since.Add(-planMaxExpiryHorizon-24*time.Hour).Format(time.RFC3339))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out, group []planPurchase
	var kinds []string
	var current, account string
	broken := false
	skipped := 0
	flush := func() {
		// An account with an unparseable event cannot be replayed reliably,
		// so none of its purchases are exported; skipped_events counts them.
		if broken {
			skipped += len(group)
		} else if len(group) > 0 {
			out = append(out, cutWindows(replayCreditExpiry(group, kinds, current), since)...)
		}
		group, kinds, current, broken = group[:0], kinds[:0], "", false
	}
	for rows.Next() {
		var p planPurchase
		var kind, at, expires string
		if err := rows.Scan(&p.account, &kind, &p.plan, &p.price, &at, &expires); err != nil {
			return nil, 0, err
		}
		if p.account != account {
			flush()
			account = p.account
		}
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(at))
		if err != nil {
			// Billing writes RFC3339Nano UTC; this is not expected.
			skipped++
			broken = true
			continue
		}
		p.start = t.UTC()
		group = append(group, p)
		kinds = append(kinds, kind)
		current = expires
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	flush()
	return out, skipped, nil
}

// replayCreditExpiry sets each purchase's paid period end with SubscribePlan's
// rules: a renew of a live plan extends its expiry, capped at
// planMaxExpiryHorizon from the renewal; anything else runs planPeriod. The
// account's latest purchase takes plan_subscriptions.expires_at_utc, billing's
// own record of the current period, when it parses.
func replayCreditExpiry(group []planPurchase, kinds []string, current string) []planPurchase {
	var expiry time.Time
	for i := range group {
		next := group[i].start.Add(planPeriod)
		if kinds[i] == "renew" && expiry.After(group[i].start) {
			next = expiry.Add(planPeriod)
			if limit := group[i].start.Add(planMaxExpiryHorizon); next.After(limit) {
				next = limit
			}
		}
		expiry = next
		group[i].periodEnd = expiry
		group[i].end = expiry
	}
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(current)); err == nil && t.After(group[len(group)-1].start) {
		last := &group[len(group)-1]
		last.periodEnd, last.end = t.UTC(), t.UTC()
	}
	return group
}

// cutWindows ends each purchase's window at the next purchase of the same
// account (purchases must be grouped by account in start order) and drops
// windows that are empty or end before since.
func cutWindows(all []planPurchase, since time.Time) []planPurchase {
	out := make([]planPurchase, 0, len(all))
	for i, p := range all {
		if i+1 < len(all) && all[i+1].account == p.account && all[i+1].start.Before(p.end) {
			p.end = all[i+1].start
		}
		if !p.end.After(p.start) || !p.end.After(since) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (h *Handler) handlePlansUsage(ctx context.Context, w http.ResponseWriter) {
	body, err := h.store.PlansUsage(ctx, h.db, time.Now())
	if err != nil {
		writeExplorerStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}
