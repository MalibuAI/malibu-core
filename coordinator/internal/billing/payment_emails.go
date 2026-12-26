package billing

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRecentPaymentMaxAge = 60 * time.Minute
	minRecentPaymentMaxAge     = 5 * time.Minute
	maxRecentPaymentMaxAge     = 24 * time.Hour
	defaultRecentPaymentLimit  = 100
	maxRecentPaymentLimit      = 500
	recentPaymentFutureSkew    = 2 * time.Minute
)

// Payment event kinds returned by ListRecentPaymentEvents.
const (
	PaymentEventKindPrepaidTopUp     = "prepaid_topup"
	PaymentEventKindAutoRecharge     = "auto_recharge"
	PaymentEventKindMalibuPlan       = "malibu_plan"
	PaymentEventKindUnlimitedInvoice = "unlimited_invoice"
)

// Payment event rails returned by ListRecentPaymentEvents.
const (
	PaymentRailCard          = "card"
	PaymentRailAutoRecharge  = "auto_recharge"
	PaymentRailBaseUSDC      = "base_usdc"
	PaymentRailTronUSDT      = "tron_usdt"
	PaymentRailX402          = "x402"
	PaymentRailPlanBalance   = "plan_balance"
	PaymentRailUnlimitedCard = "unlimited_card"
)

// RecentPaymentEvent is one non-PII payment record eligible for transactional
// confirmation emails. Amounts are denominated in credits (1 USD = 1_000_000).
type RecentPaymentEvent struct {
	EventID       string `json:"event_id"`
	Kind          string `json:"kind"`
	AccountID     string `json:"account_id"`
	Rail          string `json:"rail"`
	AmountCredits int64  `json:"amount_credits"`
	Tier          string `json:"tier,omitempty"`
	EventType     string `json:"event_type,omitempty"`
	Reference     string `json:"reference"`
	OccurredAtUTC string `json:"occurred_at_utc"`

	occurredAt time.Time
}

// ListRecentPaymentEvents returns recent credited payments across prepaid
// top-ups (card, auto-recharge, Base USDC, Tron USDT, x402), Malibu Plans
// (subscribe/upgrade/renew), and paid Unlimited Plan invoices
// (monthly/annual/seat, excluding $1 trials and revoked charges) inside
// [now - maxAge, now + 2m]. Results are sorted ascending by (occurredAt,
// eventID) and capped at limit. Queries ONLY s.reader() so it stays off the
// writer lock.
func (s *Store) ListRecentPaymentEvents(ctx context.Context, maxAge time.Duration, limit int, now time.Time) ([]RecentPaymentEvent, error) {
	if maxAge == 0 {
		maxAge = defaultRecentPaymentMaxAge
	}
	if maxAge < minRecentPaymentMaxAge || maxAge > maxRecentPaymentMaxAge {
		return nil, fmt.Errorf("%w: maxAge must be between %s and %s", ErrPlanInvalidInput, minRecentPaymentMaxAge, maxRecentPaymentMaxAge)
	}
	if limit <= 0 {
		limit = defaultRecentPaymentLimit
	}
	if limit > maxRecentPaymentLimit {
		limit = maxRecentPaymentLimit
	}

	nowUTC := now.UTC()
	minTime := nowUTC.Add(-maxAge)
	maxTime := nowUTC.Add(recentPaymentFutureSkew)
	// Subtract 2s for coarse SQL cutoff to stay safe across RFC3339Nano ASCII
	// ordering ('.' < 'Z'); exact window filtering runs in Go below.
	sqlCutoff := minTime.Add(-2 * time.Second).Format(time.RFC3339)
	sqlLimit := limit * 2
	if sqlLimit < 200 {
		sqlLimit = 200
	}
	if sqlLimit > 1000 {
		sqlLimit = 1000
	}

	reader := s.reader()
	prepaid, err := listRecentPrepaidPayments(ctx, reader, sqlCutoff, sqlLimit, minTime, maxTime)
	if err != nil {
		return nil, err
	}
	plans, err := listRecentPlanEvents(ctx, reader, sqlCutoff, sqlLimit, minTime, maxTime)
	if err != nil {
		return nil, err
	}
	unlimited, err := listRecentUnlimitedInvoices(ctx, reader, sqlCutoff, sqlLimit, minTime, maxTime)
	if err != nil {
		return nil, err
	}

	out := make([]RecentPaymentEvent, 0, len(prepaid)+len(plans)+len(unlimited))
	out = append(out, prepaid...)
	out = append(out, plans...)
	out = append(out, unlimited...)

	sort.Slice(out, func(i, j int) bool {
		if !out[i].occurredAt.Equal(out[j].occurredAt) {
			return out[i].occurredAt.Before(out[j].occurredAt)
		}
		return out[i].EventID < out[j].EventID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func listRecentPrepaidPayments(ctx context.Context, db allowanceDB, sqlCutoff string, sqlLimit int, minTime, maxTime time.Time) ([]RecentPaymentEvent, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT p.payer, p.nonce, p.account_id, p.amount_credits, p.tx_hash,
		       COALESCE(NULLIF(p.closed_at_utc, ''), p.created_at_utc) AS occurred_at_utc,
		       COALESCE(sp.source, '') AS stripe_source
		  FROM prepaid_payments p
		  LEFT JOIN prepaid_stripe_payments sp
		    ON p.payer = 'stripe'
		   AND p.nonce LIKE 'tx:stripe:%'
		   AND sp.payment_intent_id = substr(p.nonce, 11)
		 WHERE p.status = 'credited'
		   AND p.amount_credits > 0
		   AND COALESCE(NULLIF(p.closed_at_utc, ''), p.created_at_utc) >= ?
		   AND NOT (p.payer = 'stripe' AND sp.payment_intent_id IS NOT NULL AND sp.credited_credits > 0 AND sp.refunded_credits >= sp.credited_credits)
		 ORDER BY occurred_at_utc ASC, p.payer ASC, p.nonce ASC
		 LIMIT ?`,
		sqlCutoff, sqlLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("payment emails: query prepaid payments: %w", err)
	}
	defer rows.Close()

	var out []RecentPaymentEvent
	for rows.Next() {
		var payer, nonce, accountID, txHash, occurredRaw, stripeSource string
		var amountCredits int64
		if err := rows.Scan(&payer, &nonce, &accountID, &amountCredits, &txHash, &occurredRaw, &stripeSource); err != nil {
			return nil, fmt.Errorf("payment emails: scan prepaid payment: %w", err)
		}
		ts, ok := parseWindowTime(occurredRaw, minTime, maxTime)
		if !ok || accountID == "" || amountCredits <= 0 {
			continue
		}
		kind, rail, ref := classifyPrepaidPayment(payer, nonce, txHash, stripeSource)
		out = append(out, RecentPaymentEvent{
			EventID:       "prepaid:" + payer + ":" + nonce,
			Kind:          kind,
			AccountID:     accountID,
			Rail:          rail,
			AmountCredits: amountCredits,
			Reference:     ref,
			OccurredAtUTC: ts.Format(time.RFC3339),
			occurredAt:    ts,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("payment emails: iterate prepaid payments: %w", err)
	}
	return out, nil
}

func classifyPrepaidPayment(payer, nonce, txHash, stripeSource string) (kind, rail, ref string) {
	switch {
	case payer == stripePayerKey:
		ref = strings.TrimPrefix(nonce, "tx:stripe:")
		if stripeSource == "auto_recharge" {
			return PaymentEventKindAutoRecharge, PaymentRailAutoRecharge, shortPaymentRef(ref)
		}
		return PaymentEventKindPrepaidTopUp, PaymentRailCard, shortPaymentRef(ref)
	case strings.HasPrefix(nonce, "tx:tron_trc20:"):
		return PaymentEventKindPrepaidTopUp, PaymentRailTronUSDT, shortPaymentRef(strings.TrimPrefix(nonce, "tx:tron_trc20:"))
	case strings.HasPrefix(nonce, "tx:base_hd:"):
		rest := strings.TrimPrefix(nonce, "tx:base_hd:")
		if hashPart, _, ok := strings.Cut(rest, ":"); ok && hashPart != "" {
			rest = hashPart
		}
		return PaymentEventKindPrepaidTopUp, PaymentRailBaseUSDC, shortPaymentRef(rest)
	case strings.HasPrefix(nonce, "tx:"):
		return PaymentEventKindPrepaidTopUp, PaymentRailBaseUSDC, shortPaymentRef(strings.TrimPrefix(nonce, "tx:"))
	default:
		if txHash != "" {
			return PaymentEventKindPrepaidTopUp, PaymentRailX402, shortPaymentRef(txHash)
		}
		return PaymentEventKindPrepaidTopUp, PaymentRailX402, shortPaymentRef(nonce)
	}
}

func listRecentPlanEvents(ctx context.Context, db allowanceDB, sqlCutoff string, sqlLimit int, minTime, maxTime time.Time) ([]RecentPaymentEvent, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, account_id, event_type, tier, price_credits, created_at_utc
		  FROM plan_events
		 WHERE event_type IN ('subscribe', 'upgrade', 'renew')
		   AND price_credits > 0
		   AND created_at_utc >= ?
		 ORDER BY created_at_utc ASC, id ASC
		 LIMIT ?`,
		sqlCutoff, sqlLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("payment emails: query plan events: %w", err)
	}
	defer rows.Close()

	var out []RecentPaymentEvent
	for rows.Next() {
		var id, priceCredits int64
		var accountID, eventType, tier, occurredRaw string
		if err := rows.Scan(&id, &accountID, &eventType, &tier, &priceCredits, &occurredRaw); err != nil {
			return nil, fmt.Errorf("payment emails: scan plan event: %w", err)
		}
		ts, ok := parseWindowTime(occurredRaw, minTime, maxTime)
		if !ok || accountID == "" || priceCredits <= 0 || strings.EqualFold(strings.TrimSpace(tier), UnlimitedTier) {
			continue
		}
		idStr := strconv.FormatInt(id, 10)
		out = append(out, RecentPaymentEvent{
			EventID:       "plan:" + idStr,
			Kind:          PaymentEventKindMalibuPlan,
			AccountID:     accountID,
			Rail:          PaymentRailPlanBalance,
			AmountCredits: priceCredits,
			Tier:          strings.ToLower(strings.TrimSpace(tier)),
			EventType:     eventType,
			Reference:     "PLAN-" + idStr,
			OccurredAtUTC: ts.Format(time.RFC3339),
			occurredAt:    ts,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("payment emails: iterate plan events: %w", err)
	}
	return out, nil
}

func listRecentUnlimitedInvoices(ctx context.Context, db allowanceDB, sqlCutoff string, sqlLimit int, minTime, maxTime time.Time) ([]RecentPaymentEvent, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT i.stripe_invoice_id, i.account_id, i.invoice_kind, i.amount_cents, i.created_at_utc
		  FROM unlimited_subscription_invoices i
		 WHERE i.invoice_kind IN ('monthly', 'annual', 'seat')
		   AND i.amount_cents > 0
		   AND i.charge_id > 0
		   AND i.created_at_utc >= ?
		   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = i.charge_id)
		 ORDER BY i.created_at_utc ASC, i.stripe_invoice_id ASC
		 LIMIT ?`,
		sqlCutoff, sqlLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("payment emails: query unlimited invoices: %w", err)
	}
	defer rows.Close()

	var out []RecentPaymentEvent
	for rows.Next() {
		var invoiceID, accountID, invoiceKind, occurredRaw string
		var amountCents int64
		if err := rows.Scan(&invoiceID, &accountID, &invoiceKind, &amountCents, &occurredRaw); err != nil {
			return nil, fmt.Errorf("payment emails: scan unlimited invoice: %w", err)
		}
		ts, ok := parseWindowTime(occurredRaw, minTime, maxTime)
		if !ok || invoiceID == "" || accountID == "" || amountCents <= 0 {
			continue
		}
		out = append(out, RecentPaymentEvent{
			EventID:       "unlimited:" + invoiceID,
			Kind:          PaymentEventKindUnlimitedInvoice,
			AccountID:     accountID,
			Rail:          PaymentRailUnlimitedCard,
			AmountCredits: amountCents * 10_000,
			Tier:          UnlimitedTier,
			EventType:     invoiceKind,
			Reference:     shortPaymentRef(invoiceID),
			OccurredAtUTC: ts.Format(time.RFC3339),
			occurredAt:    ts,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("payment emails: iterate unlimited invoices: %w", err)
	}
	return out, nil
}

func parseWindowTime(raw string, minTime, maxTime time.Time) (time.Time, bool) {
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, false
	}
	ts = ts.UTC()
	if ts.Before(minTime) || ts.After(maxTime) {
		return time.Time{}, false
	}
	return ts, true
}

func shortPaymentRef(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= 32 {
		return s
	}
	if len(s) > 16 {
		return s[:10] + "..." + s[len(s)-6:]
	}
	return s[:32]
}
