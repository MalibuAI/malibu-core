// Read-only invariant per SPEC-007 section 3.1 (the explorer MUST be read-only); mutating queries MUST NOT be added to this file.
package explorer

import (
	"context"
	"errors"
	"net/http"
	"regexp"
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

// Sales returns the direct-sales aggregates. prepaid_holds is row-bounded;
// routed_billing_charges, media_billing_charges, promo_credit_charges, and
// plan_fee_charges use their per-account and charged_at indexes; every query is
// bounded by explorer.query_timeout_ms.
func (Store) Sales(ctx context.Context, q ReadDB, p salesParams) (map[string]any, error) {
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

	// Drive from prepaid_balances so every per-account subquery uses its index
	// (idx_routed_charges_account, idx_media_charges_account, idx_pcc_account,
	// idx_plan_fee_charges_account_end, idx_plan_fee_revocations_account)
	// instead of scanning charge tables.
	balances, err := queryMaps(ctx, q, `
		SELECT COUNT(*) AS accounts,
		       COALESCE(SUM(CASE WHEN pb.paid_credits > 0 THEN 1 ELSE 0 END), 0) AS paying_accounts,
		       COALESCE(SUM(pb.paid_credits), 0) AS paid_credits,
		       COALESCE(SUM(
		           pb.spent_credits
		         -- Same total as billing's prepaidBalance: prepaid_balances.spent_credits
		         -- is incremented only by the fleet charge path, and routed, media and
		         -- plan charges are added from their own ledgers, so nothing is counted
		         -- twice. Promo is netted per charge (UNIQUE(account_id, request_id,
		         -- source_type)), like hourly_spend; billing writes routed/media promo
		         -- rows only for prepaid charges, so this equals its per-account netting.
		         + COALESCE((SELECT SUM(MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0))
		             FROM routed_billing_charges r
		             LEFT JOIN promo_credit_charges p
		               ON p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
		             WHERE r.account_id = pb.account_id AND r.funding = 'prepaid'), 0)
		         -- Failed, cancelled and timed-out media rows have gross_credits = 0
		         -- (schema CHECKs); the outcome filter keeps this aligned with hourly_spend.
		         + COALESCE((SELECT SUM(MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0))
		             FROM media_billing_charges m
		             LEFT JOIN promo_credit_charges p
		               ON p.account_id = m.account_id AND p.request_id = m.request_id AND p.source_type = 'media'
		             WHERE m.account_id = pb.account_id AND m.funding = 'prepaid' AND m.outcome = 'succeeded'), 0)
		         -- Balance-funded Unlimited fees less any of those fees restored to PAYG.
		         -- stripe_subscription fees are entitlement only and are not spend.
		         + MAX(COALESCE((SELECT SUM(price_credits) FROM plan_fee_charges WHERE account_id = pb.account_id AND funding = 'balance'), 0)
		             - COALESCE((SELECT SUM(r.restore_credits) FROM plan_fee_revocations r
		                          JOIN plan_fee_charges c ON c.id = r.charge_id
		                         WHERE r.account_id = pb.account_id AND c.funding = 'balance'), 0), 0)
		       ), 0) AS spent_credits
		FROM prepaid_balances pb WHERE 1 = 1`+exPB, exArgs...)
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
	var spendArgs []any
	spendArgs = append(spendArgs, salesHoldsRowWindow, sinceHour)
	spendArgs = append(spendArgs, exArgs...)
	spendArgs = append(spendArgs, sinceHour)
	spendArgs = append(spendArgs, exArgs...)
	spendArgs = append(spendArgs, sinceHour)
	spendArgs = append(spendArgs, exArgs...)
	// The three sources are disjoint billing paths: prepaid_holds is the fleet
	// path; routed and media charges have their own routed_holds / media_holds
	// (their hold_id refers to those), so no request appears in two branches.
	spend, err := queryMaps(ctx, q, `
		SELECT hour, model, COUNT(*) AS requests, SUM(credits) AS credits, COUNT(DISTINCT account_id) AS accounts
		FROM (
			SELECT substr(created_at_utc, 1, 13) AS hour, model, charged_credits AS credits, account_id
			FROM prepaid_holds
			WHERE rowid > (SELECT COALESCE(MAX(rowid), 0) FROM prepaid_holds) - ?
			  AND status = 'charged' AND charged_credits > 0 AND created_at_utc >= ?`+ex+`
			UNION ALL
			SELECT substr(r.charged_at, 1, 13) AS hour,
			       COALESCE(NULLIF(r.normalized_model, ''), r.model) AS model,
			       MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0) AS credits,
			       r.account_id
			FROM routed_billing_charges r
			LEFT JOIN promo_credit_charges p
			  ON p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
			WHERE r.funding = 'prepaid' AND r.charged_at >= ?`+exR+`
			  AND MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0
			UNION ALL
			SELECT substr(m.charged_at, 1, 13) AS hour,
			       m.model AS model,
			       MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) AS credits,
			       m.account_id
			FROM media_billing_charges m
			LEFT JOIN promo_credit_charges p
			  ON p.account_id = m.account_id AND p.request_id = m.request_id AND p.source_type = 'media'
			WHERE m.funding = 'prepaid' AND m.outcome = 'succeeded' AND m.charged_at >= ?`+exM+`
			  AND MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0
		)
		GROUP BY 1, 2 ORDER BY 1, 2`, spendArgs...)
	if err != nil {
		return nil, err
	}
	// Bounded daily spend (net of promo credits) over the days window using the
	// same three disjoint billing paths as hourly_spend: prepaid_holds is
	// rowid-bounded (truncation reported via daily_spend_truncated),
	// routed_billing_charges uses idx_routed_charges_charged_at, and
	// promo_credit_charges enforces UNIQUE(account_id, request_id, source_type)
	// so the LEFT JOIN is at most 1:1 and cannot fan out rows.
	var dailySpendArgs []any
	dailySpendArgs = append(dailySpendArgs, salesHoldsRowWindow, sinceDay)
	dailySpendArgs = append(dailySpendArgs, exArgs...)
	dailySpendArgs = append(dailySpendArgs, sinceDay)
	dailySpendArgs = append(dailySpendArgs, exArgs...)
	dailySpendArgs = append(dailySpendArgs, sinceDay)
	dailySpendArgs = append(dailySpendArgs, exArgs...)
	dailySpend, err := queryMaps(ctx, q, `
		SELECT day, COUNT(*) AS requests, SUM(credits) AS credits, COUNT(DISTINCT account_id) AS accounts
		FROM (
			SELECT substr(created_at_utc, 1, 10) AS day, charged_credits AS credits, account_id
			FROM prepaid_holds
			WHERE rowid > (SELECT COALESCE(MAX(rowid), 0) FROM prepaid_holds) - ?
			  AND status = 'charged' AND charged_credits > 0 AND created_at_utc >= ?`+ex+`
			UNION ALL
			SELECT substr(r.charged_at, 1, 10) AS day,
			       MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0) AS credits,
			       r.account_id
			FROM routed_billing_charges r
			LEFT JOIN promo_credit_charges p
			  ON p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
			WHERE r.funding = 'prepaid' AND r.charged_at >= ?`+exR+`
			  AND MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0
			UNION ALL
			SELECT substr(m.charged_at, 1, 10) AS day,
			       MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) AS credits,
			       m.account_id
			FROM media_billing_charges m
			LEFT JOIN promo_credit_charges p
			  ON p.account_id = m.account_id AND p.request_id = m.request_id AND p.source_type = 'media'
			WHERE m.funding = 'prepaid' AND m.outcome = 'succeeded' AND m.charged_at >= ?`+exM+`
			  AND MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0
		)
		GROUP BY 1 ORDER BY 1`, dailySpendArgs...)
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
		GROUP BY 1 ORDER BY 1`, withArgs(exArgs, sinceDay)...)
	if err != nil {
		return nil, err
	}
	unlimitedDiscountsSummary, err := queryMaps(ctx, q, `
		SELECT COALESCE(SUM(CASE WHEN subtotal_cents > 0 THEN subtotal_cents ELSE amount_cents END * 10000), 0) AS gross_before_discount_credits,
		       COALESCE(SUM(discount_cents * 10000), 0) AS discount_credits,
		       COALESCE(SUM(amount_cents * 10000), 0) AS net_cash_credits
		FROM unlimited_subscription_invoices
		WHERE amount_cents > 0 AND charge_id > 0 AND created_at_utc >= ?`+ex, withArgs(exArgs, sinceDay)...)
	if err != nil {
		return nil, err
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
		"unlimited_discounts_summary": firstOrNil(unlimitedDiscountsSummary),
		"new_payers":                  newPayers,
		"recent_payments":             recent,
		"top_accounts":                top,
		"disputes":                    disputes,
		"plans":                       plans,
		"hourly_spend":                spend,
	}, nil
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
