// Read-only invariant per SPEC-007 section 3.1 (the explorer MUST be read-only); mutating queries MUST NOT be added to this file.
package explorer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Direct-sales read model: prepaid top-ups by rail, refunds, disputes, new
// paying accounts and charged usage, for the operator sales dashboard.
// Amounts are credits (micro-USD), aggregated per UTC day or hour.

const (
	salesDefaultDays       = 35
	salesMaxDays           = 90
	salesDefaultSpendHours = 49
	salesMaxSpendHours     = 168
	salesMaxExcluded       = 50
	salesRecentLimit       = 50
	salesTopAccountsLimit  = 15
	salesTopAccountsDays   = 30
)

// prepaid_holds has no time index: the charged-usage scan reads at most the
// newest salesHoldsRowWindow rowids, then filters on created_at_utc. A var so
// tests can exercise truncation; not configurable at runtime.
var salesHoldsRowWindow = 300_000

var salesAccountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_:.@-]{1,128}$`)

// salesRailSQL classifies a credited prepaid_payments row by the five billing
// writers: Stripe top-ups use payer 'stripe'; x402 authorizations a 0x payer
// and hex nonce; direct and Base HD USDC deposits a 0x payer and 'tx:' nonce;
// Tron deposits a lowercased base58 payer ('t...') with a non-0x pay_to.
// Anything else is 'other', so a new source is never counted as an existing rail.
const salesRailSQL = `CASE
	WHEN payer = 'stripe' THEN 'card'
	WHEN payer LIKE '0x%' AND nonce LIKE 'tx:%' THEN 'usdc_direct'
	WHEN payer LIKE '0x%' THEN 'x402'
	WHEN payer LIKE 't%' AND nonce LIKE 'tx:%' AND pay_to NOT LIKE '0x%' THEN 'tron'
	ELSE 'other' END`

const salesPaidAtSQL = `COALESCE(NULLIF(closed_at_utc, ''), created_at_utc)`

// salesDirectPaidSQL is every Direct payment: credited prepaid deposits plus
// paid Unlimited subscription invoices. An invoice row is written only when
// Stripe reports it paid (invoice.paid), so created_at_utc is the paid time;
// a paid invoice that could not grant (canceled, rejected, refunded) keeps
// charge_id 0 and is left out. Card payments for a subscription invoice never
// become prepaid_payments rows (prepaid_stripe.go refuses their payment
// intents, and the invoice path refuses a payment intent already used as a
// deposit), so the two sets do not overlap. Invoice cents become credits at
// 10,000 credits per cent ($1 = 1,000,000 credits).
const salesDirectPaidSQL = `(
	SELECT account_id, ` + salesPaidAtSQL + ` AS paid_at, ` + salesRailSQL + ` AS rail, amount_credits
	FROM prepaid_payments WHERE status = 'credited'
	UNION ALL
	SELECT account_id, created_at_utc AS paid_at, 'unlimited_card' AS rail, amount_cents * 10000 AS amount_credits
	FROM unlimited_subscription_invoices WHERE amount_cents > 0 AND charge_id > 0
)`

type salesParams struct {
	days           int
	spendHours     int
	exclude        []string
	includeGateway bool
	now            time.Time
}

func parseSalesParams(r *http.Request, now time.Time) (salesParams, error) {
	q := r.URL.Query()
	p := salesParams{days: salesDefaultDays, spendHours: salesDefaultSpendHours, includeGateway: true, now: now.UTC()}
	if raw := q.Get("include_gateway"); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return p, errors.New("invalid include_gateway")
		}
		p.includeGateway = b
	}
	if raw := q.Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > salesMaxDays {
			return p, errors.New("invalid days")
		}
		p.days = n
	}
	if raw := q.Get("spend_hours"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > salesMaxSpendHours {
			return p, errors.New("invalid spend_hours")
		}
		p.spendHours = n
	}
	seen := map[string]bool{}
	for _, raw := range q["exclude_account"] {
		for _, id := range strings.Split(raw, ",") {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			if !salesAccountIDPattern.MatchString(id) {
				return p, errors.New("invalid exclude_account")
			}
			seen[id] = true
			p.exclude = append(p.exclude, id)
		}
	}
	if len(p.exclude) > salesMaxExcluded {
		return p, errors.New("too many exclude_account values")
	}
	return p, nil
}

// exclusionCol returns " AND <col> NOT IN (?,...)" and its args.
func (p salesParams) exclusionCol(col string) (string, []any) {
	if len(p.exclude) == 0 {
		return "", nil
	}
	args := make([]any, len(p.exclude))
	for i, id := range p.exclude {
		args[i] = id
	}
	return " AND " + col + " NOT IN (?" + strings.Repeat(",?", len(p.exclude)-1) + ")", args
}

// exclusion returns " AND account_id NOT IN (?,...)" and its args.
func (p salesParams) exclusion() (string, []any) {
	return p.exclusionCol("account_id")
}

func withArgs(head []any, tail ...any) []any {
	return append(append([]any{}, head...), tail...)
}

// ErrRollupNotReady is returned by Sales and PlansUsage while the background
// routed-charge rollup backfill or a force_rebuild reset is still in progress.
var ErrRollupNotReady = errors.New("routed charge rollups not ready")

func checkRoutedChargeRollupReady(ctx context.Context, q ReadDB) error {
	var complete, force int64
	if err := q.QueryRowContext(ctx, `
		SELECT COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'backfill_complete'), 0),
		       COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'force_rebuild'), 0)`).Scan(&complete, &force); err != nil {
		return err
	}
	if complete != 1 || force != 0 {
		return ErrRollupNotReady
	}
	return nil
}

// Sales returns the direct-sales aggregates. prepaid_holds is row-bounded;
// routed spend reads the trigger-maintained hourly/daily rollups (plus any
// undrained routed_charge_promo_pending deltas), media uses
// idx_media_charges_charged_at, and plan_fee_charges uses its per-account
// indexes; every query is bounded by explorer.query_timeout_ms.
func (Store) Sales(ctx context.Context, q ReadDB, p salesParams) (map[string]any, error) {
	if db, ok := q.(*sql.DB); ok {
		// Pin readiness check and rollup reads to one WAL snapshot so a
		// concurrent force_rebuild reset cannot return 200 OK over empty data.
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
	ex, exArgs := p.exclusion()
	exPB, _ := p.exclusionCol("pb.account_id")
	exR, _ := p.exclusionCol("r.account_id")
	exM, _ := p.exclusionCol("m.account_id")
	sinceDay := p.now.AddDate(0, 0, -p.days).Format("2006-01-02")
	topSince := p.now.AddDate(0, 0, -salesTopAccountsDays).Format("2006-01-02")
	sinceHour := p.now.Add(-time.Duration(p.spendHours) * time.Hour).Format("2006-01-02T15")
	// prepaid_payments holds one row per deposit (a small table). The paid-at
	// expression cannot use an index, so these queries scan it; the explorer
	// query timeout bounds them. Revisit with an index if deposits grow large.
	credited := ` FROM ` + salesDirectPaidSQL + ` WHERE 1 = 1` + ex

	// Drive from prepaid_balances and join prepaid_ledger_totals so routed and
	// media lifetime totals are O(1) primary-key lookups matching
	// billing.prepaidBalance (ADR-001). Plan fee charges/revocations use
	// idx_plan_fee_charges_account_end and idx_plan_fee_revocations_account.
	balances, err := queryMaps(ctx, q, `
		SELECT COUNT(*) AS accounts,
		       COALESCE(SUM(CASE WHEN pb.paid_credits > 0 THEN 1 ELSE 0 END), 0) AS paying_accounts,
		       COALESCE(SUM(pb.paid_credits), 0) AS paid_credits,
		       COALESCE(SUM(
		           pb.spent_credits
		         -- Same total as billing's prepaidBalance: prepaid_balances.spent_credits
		         -- is incremented only by the fleet charge path, and routed, media and
		         -- plan charges are added from their own ledgers, so nothing is counted
		         -- twice. prepaid_ledger_totals keeps running gross and promo totals per
		         -- account (triggers maintain them in the same write tx), and billing
		         -- writes routed/media promo rows only for prepaid charges, with failed
		         -- media rows constrained to gross_credits = 0.
		         + MAX(COALESCE(plt.routed_prepaid_gross_credits - plt.routed_promo_credits, 0), 0)
		         + MAX(COALESCE(plt.media_prepaid_gross_credits - plt.media_promo_credits, 0), 0)
		         -- Balance-funded Unlimited fees less any of those fees restored to PAYG.
		         -- stripe_subscription fees are entitlement only and are not spend.
		         + MAX(COALESCE(pfc.fee_credits, 0) - COALESCE(pfr.restore_credits, 0), 0)
		       ), 0) AS spent_credits
		FROM prepaid_balances pb
		LEFT JOIN prepaid_ledger_totals plt ON plt.account_id = pb.account_id
		LEFT JOIN (
			SELECT account_id, SUM(price_credits) AS fee_credits
			FROM plan_fee_charges
			WHERE funding = 'balance'
			GROUP BY account_id
		) pfc ON pfc.account_id = pb.account_id
		LEFT JOIN (
			SELECT r.account_id, SUM(r.restore_credits) AS restore_credits
			FROM plan_fee_revocations r
			JOIN plan_fee_charges c ON c.id = r.charge_id
			WHERE c.funding = 'balance'
			GROUP BY r.account_id
		) pfr ON pfr.account_id = pb.account_id
		WHERE 1 = 1`+exPB, exArgs...)
	if err != nil {
		return nil, err
	}
	daily, err := queryMaps(ctx, q, `
		SELECT substr(paid_at, 1, 10) AS day, rail,
		       COUNT(*) AS payments, SUM(amount_credits) AS credits, COUNT(DISTINCT account_id) AS payers`+
		credited+` AND paid_at >= ?
		GROUP BY 1, 2 ORDER BY 1, 2`, withArgs(exArgs, sinceDay)...)
	if err != nil {
		return nil, err
	}
	// refunded_credits combines PAYG Stripe refunds (cumulative per payment
	// intent, dated to updated_at_utc) and refunded Unlimited card subscription
	// periods (plan_fee_revocations joined to stripe_subscription plan_fee_charges).
	// Each annual invoice splits its total across 12 slices whose price_credits
	// sum to amount_cents * 10000 and plan_fee_revocations has UNIQUE(charge_id),
	// so SUM(c.price_credits) counts each revoked slice once with zero double-counting.
	// Disputes (reason = 'stripe_dispute') are excluded because they are reported
	// separately in prepaid_stripe_disputes.
	var refundArgs []any
	refundArgs = append(refundArgs, sinceDay)
	refundArgs = append(refundArgs, exArgs...)
	refundArgs = append(refundArgs, sinceDay)
	refundArgs = append(refundArgs, exArgs...)
	refunds, err := queryMaps(ctx, q, `
		SELECT day, SUM(refunded_credits) AS refunded_credits
		FROM (
			SELECT substr(updated_at_utc, 1, 10) AS day, refunded_credits
			FROM prepaid_stripe_payments
			WHERE refunded_credits > 0 AND updated_at_utc >= ?`+ex+`
			UNION ALL
			SELECT substr(r.created_at_utc, 1, 10) AS day, c.price_credits AS refunded_credits
			FROM plan_fee_revocations r
			JOIN plan_fee_charges c ON c.id = r.charge_id
			WHERE c.funding = 'stripe_subscription'
			  AND r.reason IN ('stripe_refund', 'operator_refund')
			  AND r.created_at_utc >= ?`+exR+`
		)
		GROUP BY 1 ORDER BY 1`, refundArgs...)
	if err != nil {
		return nil, err
	}
	newPayers, err := queryMaps(ctx, q, `
		SELECT substr(first_paid, 1, 10) AS day, COUNT(*) AS new_payers FROM (
			SELECT account_id, MIN(paid_at) AS first_paid`+credited+` GROUP BY account_id
		) WHERE first_paid >= ? GROUP BY 1 ORDER BY 1`, withArgs(exArgs, sinceDay)...)
	if err != nil {
		return nil, err
	}
	recent, err := queryMaps(ctx, q, `
		SELECT paid_at AS ts, rail, amount_credits AS credits, account_id`+
		credited+` ORDER BY ts DESC LIMIT ?`, withArgs(exArgs, salesRecentLimit)...)
	if err != nil {
		return nil, err
	}
	top, err := queryMaps(ctx, q, `
		SELECT account_id, SUM(amount_credits) AS paid_credits, COUNT(*) AS payments,
		       MAX(paid_at) AS last_paid`+credited+` AND paid_at >= ?
		GROUP BY account_id ORDER BY paid_credits DESC, account_id LIMIT ?`,
		withArgs(exArgs, topSince, salesTopAccountsLimit)...)
	if err != nil {
		return nil, err
	}
	disputes, err := queryMaps(ctx, q, `
		SELECT status, COUNT(*) AS n, COALESCE(SUM(amount_credits), 0) AS credits,
		       COALESCE(SUM(shortfall_credits), 0) AS shortfall_credits
		FROM prepaid_stripe_disputes WHERE 1 = 1`+ex+` GROUP BY status ORDER BY status`, exArgs...)
	if err != nil {
		return nil, err
	}
	plans, err := queryMaps(ctx, q, `
		SELECT tier, COUNT(*) AS active, COALESCE(SUM(price_credits), 0) AS price_credits
		FROM plan_subscriptions
		WHERE status = 'active'`+ex+`
		GROUP BY tier ORDER BY tier`, exArgs...)
	if err != nil {
		return nil, err
	}
	// Single-pass row-bounded scan of prepaid_holds covering both hourly and daily windows.
	// SQLite applies `rowid > MAX(rowid) - salesHoldsRowWindow` across the table before
	// date filtering, so scanning once with min(sinceDay, sinceHour[:10]) returns the
	// union of the two previous row-bounded scans. Since sinceHour is always 13-char UTC
	// "2006-01-02T15" (line 185), for standard >=13-char timestamps
	// substr(created_at_utc, 1, 13) >= sinceHour matches created_at_utc >= sinceHour.
	// Both spend_truncated and daily_spend_truncated below are unchanged and compare the
	// single salesHoldsRowWindow boundary row independently against sinceHour and sinceDay.
	minHoldsSince := sinceDay
	if len(sinceHour) >= 10 && sinceHour[:10] < minHoldsSince {
		minHoldsSince = sinceHour[:10]
	}
	holdsArgs := append([]any{salesHoldsRowWindow, minHoldsSince}, exArgs...)
	holdRows, err := queryMaps(ctx, q, `
		SELECT substr(created_at_utc, 1, 13) AS hour, model, account_id,
		       COUNT(*) AS reqs, SUM(charged_credits) AS credits
		FROM prepaid_holds
		WHERE rowid > (SELECT COALESCE(MAX(rowid), 0) FROM prepaid_holds) - ?
		  AND status = 'charged' AND charged_credits > 0 AND created_at_utc >= ?`+ex+`
		GROUP BY 1, 2, 3`, holdsArgs...)
	if err != nil {
		return nil, err
	}

	var hourlyArgs []any
	hourlyArgs = append(hourlyArgs, sinceHour)
	hourlyArgs = append(hourlyArgs, exArgs...)
	hourlyArgs = append(hourlyArgs, sinceHour)
	hourlyArgs = append(hourlyArgs, exArgs...)
	hourlyArgs = append(hourlyArgs, sinceHour)
	hourlyArgs = append(hourlyArgs, exArgs...)
	// The three sources are disjoint billing paths: prepaid_holds (loaded above)
	// is the fleet path; routed reads the trigger-maintained hourly rollup (plus any
	// undrained routed_charge_promo_pending deltas from raw SQL inserts or
	// rollback windows) without scanning routed_billing_charges; media uses
	// idx_media_charges_charged_at and skips promo probes when gross_credits = 0.
	// Per-account grouping on routed before HAVING SUM(net_credits) > 0 keeps
	// requests, credits, and COUNT(DISTINCT account_id) exact across all paths.
	// Result size is bounded by salesMaxSpendHours (168h) and explorer.query_timeout_ms (3s).
	hourlyRoutedMedia, err := queryMaps(ctx, q, `
		SELECT hour_utc AS hour, model, account_id,
		       SUM(net_pos) AS reqs,
		       MAX(SUM(net_credits), 0) AS credits
		FROM (
			SELECT hour_utc, model, account_id,
			       prepaid_gross_positive_requests - prepaid_fully_promo_requests AS net_pos,
			       prepaid_gross_credits - prepaid_promo_credits AS net_credits
			FROM routed_charge_hourly_rollup
			WHERE hour_utc >= ? AND funding = 'prepaid'
			  AND (prepaid_gross_credits > 0 OR prepaid_promo_credits > 0)`+ex+`
			UNION ALL
			SELECT substr(r.charged_at, 1, 13) AS hour_utc,
			       COALESCE(NULLIF(r.normalized_model, ''), r.model) AS model,
			       r.account_id,
			       -pd.delta_full AS net_pos,
			       -pd.delta_promo AS net_credits
			FROM routed_charge_promo_pending pd
			CROSS JOIN promo_credit_charges p ON p.id = pd.promo_id
			CROSS JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
			WHERE r.funding = 'prepaid' AND substr(r.charged_at, 1, 13) >= ?`+exR+`
		)
		GROUP BY 1, 2, 3
		HAVING SUM(net_credits) > 0
		UNION ALL
		SELECT substr(m.charged_at, 1, 13) AS hour,
		       m.model AS model,
		       m.account_id,
		       1 AS reqs,
		       MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) AS credits
		FROM media_billing_charges m
		LEFT JOIN promo_credit_charges p
		  ON m.gross_credits > 0 AND p.account_id = m.account_id AND p.request_id = m.request_id AND p.source_type = 'media'
		WHERE m.funding = 'prepaid' AND m.outcome = 'succeeded' AND m.charged_at >= ?`+exM+`
		  AND MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0`, hourlyArgs...)
	if err != nil {
		return nil, err
	}

	// Bounded daily spend (net of promo credits) over the days window using the
	// same three disjoint billing paths as hourly_spend: prepaid_holds is reused
	// from the single-pass scan above (truncation reported via
	// daily_spend_truncated), routed reads routed_charge_daily_rollup (plus any
	// undrained promo pending deltas), and media uses idx_media_charges_charged_at.
	var dailySpendArgs []any
	dailySpendArgs = append(dailySpendArgs, sinceDay)
	dailySpendArgs = append(dailySpendArgs, exArgs...)
	dailySpendArgs = append(dailySpendArgs, sinceDay)
	dailySpendArgs = append(dailySpendArgs, exArgs...)
	dailySpendArgs = append(dailySpendArgs, sinceDay)
	dailySpendArgs = append(dailySpendArgs, exArgs...)
	dailyRoutedMedia, err := queryMaps(ctx, q, `
		SELECT day_utc AS day, account_id,
		       SUM(net_pos) AS reqs,
		       MAX(SUM(net_credits), 0) AS credits
		FROM (
			SELECT day_utc, account_id,
			       prepaid_gross_positive_requests - prepaid_fully_promo_requests AS net_pos,
			       prepaid_gross_credits - prepaid_promo_credits AS net_credits
			FROM routed_charge_daily_rollup
			WHERE day_utc >= ? AND funding = 'prepaid'
			  AND (prepaid_gross_credits > 0 OR prepaid_promo_credits > 0)`+ex+`
			UNION ALL
			SELECT substr(r.charged_at, 1, 10) AS day_utc,
			       r.account_id,
			       -pd.delta_full AS net_pos,
			       -pd.delta_promo AS net_credits
			FROM routed_charge_promo_pending pd
			CROSS JOIN promo_credit_charges p ON p.id = pd.promo_id
			CROSS JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
			WHERE r.funding = 'prepaid' AND substr(r.charged_at, 1, 10) >= ?`+exR+`
		)
		GROUP BY 1, 2
		HAVING SUM(net_credits) > 0
		UNION ALL
		SELECT substr(m.charged_at, 1, 10) AS day,
		       m.account_id,
		       1 AS reqs,
		       MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) AS credits
		FROM media_billing_charges m
		LEFT JOIN promo_credit_charges p
		  ON m.gross_credits > 0 AND p.account_id = m.account_id AND p.request_id = m.request_id AND p.source_type = 'media'
		WHERE m.funding = 'prepaid' AND m.outcome = 'succeeded' AND m.charged_at >= ?`+exM+`
		  AND MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0`, dailySpendArgs...)
	if err != nil {
		return nil, err
	}

	spend, dailySpend, err := mergeSalesSpend(holdRows, hourlyRoutedMedia, dailyRoutedMedia, sinceHour, sinceDay)
	if err != nil {
		return nil, err
	}
	// The scan is truncated when the newest row it skipped (the boundary row)
	// is still inside the spend window: older in-window holds were not read.
	// The boundary lookup is a rowid seek.
	boundary, err := queryMaps(ctx, q, `
		SELECT created_at_utc FROM prepaid_holds
		WHERE rowid <= (SELECT COALESCE(MAX(rowid), 0) FROM prepaid_holds) - ?
		ORDER BY rowid DESC LIMIT 1`, salesHoldsRowWindow)
	if err != nil {
		return nil, err
	}
	spendTruncated := false
	dailySpendTruncated := false
	if len(boundary) == 1 {
		if ts, ok := boundary[0]["created_at_utc"].(string); ok {
			if ts >= sinceHour {
				spendTruncated = true
			}
			if ts >= sinceDay {
				dailySpendTruncated = true
			}
		}
	}
	unlimitedDiscountsDaily, err := queryMaps(ctx, q, `
		SELECT substr(created_at_utc, 1, 10) AS day,
		       COUNT(*) AS payments,
		       COALESCE(SUM(CASE WHEN subtotal_cents > 0 THEN subtotal_cents ELSE amount_cents END * 10000), 0) AS gross_before_discount_credits,
		       COALESCE(SUM(discount_cents * 10000), 0) AS discount_credits,
		       COALESCE(SUM(amount_cents * 10000), 0) AS net_cash_credits
		FROM unlimited_subscription_invoices
		WHERE amount_cents > 0 AND charge_id > 0 AND created_at_utc >= ?`+ex+`
		GROUP BY 1 ORDER BY 1`, withArgs([]any{sinceDay}, exArgs...)...)
	if err != nil {
		return nil, err
	}
	var sumGross, sumDiscount, sumNet int64
	for _, row := range unlimitedDiscountsDaily {
		if v, ok := row["gross_before_discount_credits"].(int64); ok {
			sumGross += v
		}
		if v, ok := row["discount_credits"].(int64); ok {
			sumDiscount += v
		}
		if v, ok := row["net_cash_credits"].(int64); ok {
			sumNet += v
		}
	}
	unlimitedDiscountsSummary := map[string]any{
		"gross_before_discount_credits": sumGross,
		"discount_credits":              sumDiscount,
		"net_cash_credits":              sumNet,
	}
	return map[string]any{
		"window": map[string]any{
			"days": p.days, "since_day_utc": sinceDay,
			"spend_hours": p.spendHours, "since_hour_utc": sinceHour,
			"holds_row_window": salesHoldsRowWindow,
			// These two blocks do not follow days: top accounts always cover
			// salesTopAccountsDays, recent payments are the latest N of all time.
			"top_accounts_days":     salesTopAccountsDays,
			"recent_payments_limit": salesRecentLimit,
			// PAYG Stripe refunds are dated to updated_at_utc (latest refund);
			// Unlimited subscription refunds are dated to revocation created_at_utc.
			"refunds_dated_by": "latest_refund",
		},
		"spend_truncated":             spendTruncated,
		"daily_spend_truncated":       dailySpendTruncated,
		"excluded_accounts":           len(p.exclude),
		"balances":                    firstOrNil(balances),
		"daily_payments":              daily,
		"daily_refunds":               refunds,
		"daily_spend":                 dailySpend,
		"unlimited_discounts_daily":   unlimitedDiscountsDaily,
		"unlimited_discounts_summary": unlimitedDiscountsSummary,
		"new_payers":                  newPayers,
		"recent_payments":             recent,
		"top_accounts":                top,
		"disputes":                    disputes,
		"plans":                       plans,
		"hourly_spend":                spend,
	}, nil
}

type spendBucket struct {
	requests int64
	credits  int64
	accounts map[string]struct{}
}

func addSatInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// Match SQL COUNT(DISTINCT account_id): ignore NULL (hasAccount == false),
// count non-NULL strings including "" (hasAccount == true).
func (b *spendBucket) add(accountID string, hasAccount bool, reqs, credits int64) {
	b.requests = addSatInt64(b.requests, reqs)
	b.credits = addSatInt64(b.credits, credits)
	if hasAccount {
		b.accounts[accountID] = struct{}{}
	}
}

func asString(v any, col string) (string, error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("explorer sales: unexpected %s type %T", col, v)
	}
	return s, nil
}

func asNullableString(v any, col string) (string, bool, error) {
	if v == nil {
		return "", false, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", false, fmt.Errorf("explorer sales: unexpected %s type %T", col, v)
	}
	return s, true, nil
}

// queryMaps uses modernc.org/sqlite, which scans SQLite INTEGER/SUM/COUNT results as int64
// (and nil for empty SUM). Reject unexpected types and non-integer/out-of-range float64s.
func asInt64(v any, col string) (int64, error) {
	if v == nil {
		return 0, nil
	}
	switch n := v.(type) {
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < float64(math.MinInt64) || n >= 9223372036854775808.0 {
			return 0, fmt.Errorf("explorer sales: non-integer or out-of-range %s value %v", col, n)
		}
		return int64(n), nil
	default:
		return 0, fmt.Errorf("explorer sales: unexpected %s type %T", col, v)
	}
}

func mergeSalesSpend(
	holdRows, hourlyRoutedMedia, dailyRoutedMedia []map[string]any,
	sinceHour, sinceDay string,
) ([]map[string]any, []map[string]any, error) {
	type hourlyKey struct {
		hour  string
		model string
	}
	hourly := make(map[hourlyKey]*spendBucket)
	daily := make(map[string]*spendBucket)

	addHourly := func(hour, model, accountID string, hasAccount bool, reqs, credits int64) {
		k := hourlyKey{hour: hour, model: model}
		b := hourly[k]
		if b == nil {
			b = &spendBucket{accounts: make(map[string]struct{})}
			hourly[k] = b
		}
		b.add(accountID, hasAccount, reqs, credits)
	}
	addDaily := func(day, accountID string, hasAccount bool, reqs, credits int64) {
		b := daily[day]
		if b == nil {
			b = &spendBucket{accounts: make(map[string]struct{})}
			daily[day] = b
		}
		b.add(accountID, hasAccount, reqs, credits)
	}

	for _, r := range holdRows {
		hour, err := asString(r["hour"], "hold.hour")
		if err != nil {
			return nil, nil, err
		}
		model, err := asString(r["model"], "hold.model")
		if err != nil {
			return nil, nil, err
		}
		acct, hasAcct, err := asNullableString(r["account_id"], "hold.account_id")
		if err != nil {
			return nil, nil, err
		}
		reqs, err := asInt64(r["reqs"], "hold.reqs")
		if err != nil {
			return nil, nil, err
		}
		credits, err := asInt64(r["credits"], "hold.credits")
		if err != nil {
			return nil, nil, err
		}
		if hour >= sinceHour {
			addHourly(hour, model, acct, hasAcct, reqs, credits)
		}
		day := hour
		if len(day) >= 10 {
			day = day[:10]
		}
		if day >= sinceDay {
			addDaily(day, acct, hasAcct, reqs, credits)
		}
	}
	for _, r := range hourlyRoutedMedia {
		hour, err := asString(r["hour"], "hourly.hour")
		if err != nil {
			return nil, nil, err
		}
		model, err := asString(r["model"], "hourly.model")
		if err != nil {
			return nil, nil, err
		}
		acct, hasAcct, err := asNullableString(r["account_id"], "hourly.account_id")
		if err != nil {
			return nil, nil, err
		}
		reqs, err := asInt64(r["reqs"], "hourly.reqs")
		if err != nil {
			return nil, nil, err
		}
		credits, err := asInt64(r["credits"], "hourly.credits")
		if err != nil {
			return nil, nil, err
		}
		addHourly(hour, model, acct, hasAcct, reqs, credits)
	}
	for _, r := range dailyRoutedMedia {
		day, err := asString(r["day"], "daily.day")
		if err != nil {
			return nil, nil, err
		}
		acct, hasAcct, err := asNullableString(r["account_id"], "daily.account_id")
		if err != nil {
			return nil, nil, err
		}
		reqs, err := asInt64(r["reqs"], "daily.reqs")
		if err != nil {
			return nil, nil, err
		}
		credits, err := asInt64(r["credits"], "daily.credits")
		if err != nil {
			return nil, nil, err
		}
		addDaily(day, acct, hasAcct, reqs, credits)
	}

	hourlyKeys := make([]hourlyKey, 0, len(hourly))
	for k := range hourly {
		hourlyKeys = append(hourlyKeys, k)
	}
	sort.Slice(hourlyKeys, func(i, j int) bool {
		if hourlyKeys[i].hour != hourlyKeys[j].hour {
			return hourlyKeys[i].hour < hourlyKeys[j].hour
		}
		return hourlyKeys[i].model < hourlyKeys[j].model
	})
	spendOut := make([]map[string]any, 0, len(hourlyKeys))
	for _, k := range hourlyKeys {
		b := hourly[k]
		spendOut = append(spendOut, map[string]any{
			"hour":     k.hour,
			"model":    k.model,
			"requests": b.requests,
			"credits":  b.credits,
			"accounts": int64(len(b.accounts)),
		})
	}

	dailyKeys := make([]string, 0, len(daily))
	for k := range daily {
		dailyKeys = append(dailyKeys, k)
	}
	sort.Strings(dailyKeys)
	dailyOut := make([]map[string]any, 0, len(dailyKeys))
	for _, d := range dailyKeys {
		b := daily[d]
		dailyOut = append(dailyOut, map[string]any{
			"day":      d,
			"requests": b.requests,
			"credits":  b.credits,
			"accounts": int64(len(b.accounts)),
		})
	}
	return spendOut, dailyOut, nil
}

func (h *Handler) handleSales(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	params, err := parseSalesParams(r, time.Now())
	if err != nil {
		writeExplorerError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	body, err := h.store.Sales(ctx, h.db, params)
	if err != nil {
		writeExplorerStorageError(w, err)
		return
	}
	// Signups and active buyers live in the gateway; best effort, like /overview.
	partial := false
	buyers := map[string]any{}
	if h.cfg.Explorer.GatewayBaseURL != "" && params.includeGateway {
		status, httpStatus, err := h.fetchGatewayJSONStatus(r, "/admin/explorer/health")
		if err != nil || httpStatus < 200 || httpStatus >= 300 {
			partial = true
		} else {
			buyers = gatewayBuyerOverview(status)
		}
	}
	body["buyers"] = buyers
	body["checked_at_utc"] = encodeTime(params.now)
	body["partial"] = partial || body["spend_truncated"] == true
	writeJSON(w, http.StatusOK, body)
}
