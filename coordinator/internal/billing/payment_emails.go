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
	maxRecentPaymentMaxAge     = 23 * time.Hour
	defaultRecentPaymentLimit  = 100
	maxRecentPaymentLimit      = 500
	recentPaymentFutureSkew    = 2 * time.Minute
	// sqlTimestampBuffer pads coarse SQL string bounds so RFC3339Nano
	// fractional-second ASCII ordering ('.' < 'Z') never drops a boundary row.
	sqlTimestampBuffer = 2 * time.Second
	// maxPaymentScanBatches bounds per-stream SQL keyset stepping per call.
	maxPaymentScanBatches = 25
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

// PaymentEventCursor advances pagination strictly past (AfterTS, AfterEventID).
type PaymentEventCursor struct {
	AfterTS      time.Time
	AfterEventID string
}

const paymentEmailIndexesSQL = `
CREATE INDEX IF NOT EXISTS idx_prepaid_payments_credited_closed_ts
    ON prepaid_payments(closed_at_utc, payer, nonce)
    WHERE status = 'credited' AND closed_at_utc IS NOT NULL AND closed_at_utc <> '';
CREATE INDEX IF NOT EXISTS idx_prepaid_payments_credited_created_ts
    ON prepaid_payments(created_at_utc, payer, nonce)
    WHERE status = 'credited' AND (closed_at_utc IS NULL OR closed_at_utc = '');
CREATE INDEX IF NOT EXISTS idx_plan_events_recent_ts
    ON plan_events(created_at_utc, id)
    WHERE event_type IN ('subscribe', 'upgrade', 'renew');
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_recent_ts
    ON unlimited_subscription_invoices(created_at_utc, stripe_invoice_id)
    WHERE invoice_kind IN ('monthly', 'annual', 'seat') AND amount_cents > 0 AND charge_id > 0;
`

// ensurePaymentEmailIndexes installs additive partial timestamp indexes used
// by ListRecentPaymentEvents so polling scales O(log N + K) with table size.
func (s *Store) ensurePaymentEmailIndexes(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, paymentEmailIndexesSQL); err != nil {
		return fmt.Errorf("payment emails: create indexes: %w", err)
	}
	return nil
}

// ListRecentPaymentEvents returns recent credited payments across prepaid
// top-ups (card, auto-recharge, Base USDC, Tron USDT, x402), Malibu Plans
// (subscribe/upgrade/renew), and paid Unlimited Plan invoices
// (monthly/annual/seat, excluding $1 trials and revoked charges) inside
// [now - maxAge, now + 2m], strictly past cursor if non-zero. Results are
// sorted ascending by (occurredAt, eventID) and capped at limit. Queries ONLY
// s.reader() so it stays off the writer lock.
func (s *Store) ListRecentPaymentEvents(ctx context.Context, maxAge time.Duration, limit int, cursor PaymentEventCursor, now time.Time) ([]RecentPaymentEvent, error) {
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
	if cursor.AfterTS.IsZero() != (strings.TrimSpace(cursor.AfterEventID) == "") {
		return nil, fmt.Errorf("%w: after_ts and after_event_id must be set together", ErrPlanInvalidInput)
	}

	nowUTC := now.UTC()
	minTime := nowUTC.Add(-maxAge)
	maxTime := nowUTC.Add(recentPaymentFutureSkew)
	hasCursor := !cursor.AfterTS.IsZero()
	afterTS := cursor.AfterTS.UTC()
	afterEventID := strings.TrimSpace(cursor.AfterEventID)

	sqlLowerTime := minTime
	if hasCursor && afterTS.After(sqlLowerTime) {
		sqlLowerTime = afterTS
	}
	sqlCutoff := sqlLowerTime.Add(-sqlTimestampBuffer).Format(time.RFC3339)
	sqlUpper := maxTime.Add(sqlTimestampBuffer).Format(time.RFC3339)

	// Per-batch SQL window; each stream steps forward via a raw SQL keyset
	// cursor until it collects limit accepted events or exhausts the range,
	// so even >200 events inside a single 2-second burst never stall pagination.
	batchLimit := limit * 2
	if batchLimit < 200 {
		batchLimit = 200
	}
	if batchLimit > 500 {
		batchLimit = 500
	}

	reader := s.reader()
	prepaid, err := listRecentPrepaidPayments(ctx, reader, sqlCutoff, sqlUpper, limit, batchLimit, minTime, maxTime, hasCursor, afterTS, afterEventID)
	if err != nil {
		return nil, err
	}
	plans, err := listRecentPlanEvents(ctx, reader, sqlCutoff, sqlUpper, limit, batchLimit, minTime, maxTime, hasCursor, afterTS, afterEventID)
	if err != nil {
		return nil, err
	}
	unlimited, err := listRecentUnlimitedInvoices(ctx, reader, sqlCutoff, sqlUpper, limit, batchLimit, minTime, maxTime, hasCursor, afterTS, afterEventID)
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

func afterCursor(ts time.Time, eventID string, hasCursor bool, afterTS time.Time, afterEventID string) bool {
	if !hasCursor {
		return true
	}
	if !ts.Equal(afterTS) {
		return ts.After(afterTS)
	}
	return eventID > afterEventID
}

func listRecentPrepaidPayments(ctx context.Context, db allowanceDB, sqlCutoff, sqlUpper string, wantLimit, batchLimit int, minTime, maxTime time.Time, hasCursor bool, afterTS time.Time, afterEventID string) ([]RecentPaymentEvent, error) {
	// Collect up to wantLimit rows *past* cursor by stepping a raw SQL keyset
	// (occurred_at_utc, payer, nonce) across the two partial-index UNION ALL branches.
	// Note: because raw ASCII order can differ from parsed instant within the same
	// second ('.' < 'Z'), we only advance the raw cursor within the scan pass and
	// collect any same-second matches inside the batch loop before sorting in Go.
	var out []RecentPaymentEvent
	hasRaw := 0
	rawTS, rawPayer, rawNonce := "", "", ""
	// When a caller passes a cursor, read strictly past any already-emitted
	// rows; we collect the full boundary second so Go sorts RFC3339Nano ties
	// accurately before returning up to wantLimit rows.
	for batch := 0; batch < maxPaymentScanBatches; batch++ {
		rows, err := db.QueryContext(ctx, `
			SELECT p.payer, p.nonce, p.account_id, p.amount_credits, p.tx_hash,
			       p.closed_at_utc AS occurred_at_utc,
			       COALESCE(sp.source, '') AS stripe_source
			  FROM prepaid_payments p
			  LEFT JOIN prepaid_stripe_payments sp
			    ON p.payer = 'stripe'
			   AND p.nonce LIKE 'tx:stripe:%'
			   AND sp.payment_intent_id = substr(p.nonce, 11)
			 WHERE p.status = 'credited'
			   AND p.closed_at_utc IS NOT NULL
			   AND p.closed_at_utc <> ''
			   AND p.closed_at_utc >= ?1
			   AND p.closed_at_utc <= ?2
			   AND p.amount_credits > 0
			   AND (?4 = 0 OR p.closed_at_utc > ?5 OR (p.closed_at_utc = ?5 AND (p.payer > ?6 OR (p.payer = ?6 AND p.nonce > ?7))))
			   AND NOT (p.payer = 'stripe' AND sp.payment_intent_id IS NOT NULL AND sp.credited_credits > 0 AND sp.refunded_credits >= sp.credited_credits)
			   AND NOT (p.payer = 'stripe' AND sp.payment_intent_id IS NOT NULL AND EXISTS (
			       SELECT 1 FROM prepaid_stripe_disputes d
			        WHERE d.account_id = p.account_id
			          AND d.payment_intent_id = sp.payment_intent_id
			          AND d.status IN ('open', 'lost')))
			 UNION ALL
			SELECT p.payer, p.nonce, p.account_id, p.amount_credits, p.tx_hash,
			       p.created_at_utc AS occurred_at_utc,
			       COALESCE(sp.source, '') AS stripe_source
			  FROM prepaid_payments p
			  LEFT JOIN prepaid_stripe_payments sp
			    ON p.payer = 'stripe'
			   AND p.nonce LIKE 'tx:stripe:%'
			   AND sp.payment_intent_id = substr(p.nonce, 11)
			 WHERE p.status = 'credited'
			   AND (p.closed_at_utc IS NULL OR p.closed_at_utc = '')
			   AND p.created_at_utc >= ?1
			   AND p.created_at_utc <= ?2
			   AND p.amount_credits > 0
			   AND (?4 = 0 OR p.created_at_utc > ?5 OR (p.created_at_utc = ?5 AND (p.payer > ?6 OR (p.payer = ?6 AND p.nonce > ?7))))
			   AND NOT (p.payer = 'stripe' AND sp.payment_intent_id IS NOT NULL AND sp.credited_credits > 0 AND sp.refunded_credits >= sp.credited_credits)
			   AND NOT (p.payer = 'stripe' AND sp.payment_intent_id IS NOT NULL AND EXISTS (
			       SELECT 1 FROM prepaid_stripe_disputes d
			        WHERE d.account_id = p.account_id
			          AND d.payment_intent_id = sp.payment_intent_id
			          AND d.status IN ('open', 'lost')))
			 ORDER BY occurred_at_utc ASC, payer ASC, nonce ASC
			 LIMIT ?3`,
			sqlCutoff, sqlUpper, batchLimit, hasRaw, rawTS, rawPayer, rawNonce,
		)
		if err != nil {
			return nil, fmt.Errorf("payment emails: query prepaid payments: %w", err)
		}
		rawCount := 0
		lastTS, lastPayer, lastNonce := "", "", ""
		for rows.Next() {
			var payer, nonce, accountID, txHash, occurredRaw, stripeSource string
			var amountCredits int64
			if err := rows.Scan(&payer, &nonce, &accountID, &amountCredits, &txHash, &occurredRaw, &stripeSource); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("payment emails: scan prepaid payment: %w", err)
			}
			rawCount++
			lastTS, lastPayer, lastNonce = occurredRaw, payer, nonce
			ts, ok := parseWindowTime(occurredRaw, minTime, maxTime)
			if !ok || accountID == "" || amountCredits <= 0 {
				continue
			}
			eventID := "prepaid:" + payer + ":" + nonce
			if !afterCursor(ts, eventID, hasCursor, afterTS, afterEventID) {
				continue
			}
			kind, rail, ref := classifyPrepaidPayment(payer, nonce, txHash, stripeSource)
			out = append(out, RecentPaymentEvent{
				EventID:       eventID,
				Kind:          kind,
				AccountID:     accountID,
				Rail:          rail,
				AmountCredits: amountCredits,
				Reference:     ref,
				OccurredAtUTC: ts.Format(time.RFC3339Nano),
				occurredAt:    ts,
			})
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("payment emails: iterate prepaid payments: %w", err)
		}
		if rawCount < batchLimit {
			break
		}
		// Keep reading past the current whole second so RFC3339Nano '.' vs 'Z'
		// ordering can never split a boundary second before sorting.
		if len(out) >= wantLimit && pastBoundarySecond(lastTS, out) {
			break
		}
		hasRaw, rawTS, rawPayer, rawNonce = 1, lastTS, lastPayer, lastNonce
	}
	return out, nil
}

// pastBoundarySecond reports whether lastRawTS is strictly beyond the whole
// second of the latest accepted event seen so far, ensuring '.' vs 'Z'
// formatting ties within one second are fully collected before stopping.
func pastBoundarySecond(lastRawTS string, out []RecentPaymentEvent) bool {
	lastTS, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(lastRawTS))
	if err != nil || len(out) == 0 {
		return false
	}
	var maxSeen time.Time
	for _, ev := range out {
		if ev.occurredAt.After(maxSeen) {
			maxSeen = ev.occurredAt
		}
	}
	return lastTS.UTC().After(maxSeen.UTC().Truncate(time.Second).Add(sqlTimestampBuffer))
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

func listRecentPlanEvents(ctx context.Context, db allowanceDB, sqlCutoff, sqlUpper string, wantLimit, batchLimit int, minTime, maxTime time.Time, hasCursor bool, afterTS time.Time, afterEventID string) ([]RecentPaymentEvent, error) {
	var out []RecentPaymentEvent
	hasRaw := 0
	rawTS := ""
	var rawID int64
	for batch := 0; batch < maxPaymentScanBatches; batch++ {
		rows, err := db.QueryContext(ctx, `
			SELECT id, account_id, event_type, tier, price_credits, created_at_utc
			  FROM plan_events
			 WHERE event_type IN ('subscribe', 'upgrade', 'renew')
			   AND price_credits > 0
			   AND LOWER(TRIM(tier)) <> ?1
			   AND created_at_utc >= ?2
			   AND created_at_utc <= ?3
			   AND (?5 = 0 OR created_at_utc > ?6 OR (created_at_utc = ?6 AND id > ?7))
			 ORDER BY created_at_utc ASC, id ASC
			 LIMIT ?4`,
			UnlimitedTier, sqlCutoff, sqlUpper, batchLimit, hasRaw, rawTS, rawID,
		)
		if err != nil {
			return nil, fmt.Errorf("payment emails: query plan events: %w", err)
		}
		rawCount := 0
		lastTS := ""
		var lastID int64
		for rows.Next() {
			var id, priceCredits int64
			var accountID, eventType, tier, occurredRaw string
			if err := rows.Scan(&id, &accountID, &eventType, &tier, &priceCredits, &occurredRaw); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("payment emails: scan plan event: %w", err)
			}
			rawCount++
			lastTS, lastID = occurredRaw, id
			ts, ok := parseWindowTime(occurredRaw, minTime, maxTime)
			if !ok || accountID == "" || priceCredits <= 0 {
				continue
			}
			idStr := strconv.FormatInt(id, 10)
			eventID := "plan:" + idStr
			if !afterCursor(ts, eventID, hasCursor, afterTS, afterEventID) {
				continue
			}
			out = append(out, RecentPaymentEvent{
				EventID:       eventID,
				Kind:          PaymentEventKindMalibuPlan,
				AccountID:     accountID,
				Rail:          PaymentRailPlanBalance,
				AmountCredits: priceCredits,
				Tier:          strings.ToLower(strings.TrimSpace(tier)),
				EventType:     eventType,
				Reference:     "PLAN-" + idStr,
				OccurredAtUTC: ts.Format(time.RFC3339Nano),
				occurredAt:    ts,
			})
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("payment emails: iterate plan events: %w", err)
		}
		if rawCount < batchLimit {
			break
		}
		if len(out) >= wantLimit && pastBoundarySecond(lastTS, out) {
			break
		}
		hasRaw, rawTS, rawID = 1, lastTS, lastID
	}
	return out, nil
}

func listRecentUnlimitedInvoices(ctx context.Context, db allowanceDB, sqlCutoff, sqlUpper string, wantLimit, batchLimit int, minTime, maxTime time.Time, hasCursor bool, afterTS time.Time, afterEventID string) ([]RecentPaymentEvent, error) {
	var out []RecentPaymentEvent
	hasRaw := 0
	rawTS, rawInv := "", ""
	for batch := 0; batch < maxPaymentScanBatches; batch++ {
		rows, err := db.QueryContext(ctx, `
			SELECT i.stripe_invoice_id, i.account_id, i.invoice_kind, i.amount_cents, i.created_at_utc
			  FROM unlimited_subscription_invoices i
			 WHERE i.invoice_kind IN ('monthly', 'annual', 'seat')
			   AND i.amount_cents > 0
			   AND i.charge_id > 0
			   AND i.created_at_utc >= ?1
			   AND i.created_at_utc <= ?2
			   AND (?4 = 0 OR i.created_at_utc > ?5 OR (i.created_at_utc = ?5 AND i.stripe_invoice_id > ?6))
			   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = i.charge_id)
			 ORDER BY i.created_at_utc ASC, i.stripe_invoice_id ASC
			 LIMIT ?3`,
			sqlCutoff, sqlUpper, batchLimit, hasRaw, rawTS, rawInv,
		)
		if err != nil {
			return nil, fmt.Errorf("payment emails: query unlimited invoices: %w", err)
		}
		rawCount := 0
		lastTS, lastInv := "", ""
		for rows.Next() {
			var invoiceID, accountID, invoiceKind, occurredRaw string
			var amountCents int64
			if err := rows.Scan(&invoiceID, &accountID, &invoiceKind, &amountCents, &occurredRaw); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("payment emails: scan unlimited invoice: %w", err)
			}
			rawCount++
			lastTS, lastInv = occurredRaw, invoiceID
			ts, ok := parseWindowTime(occurredRaw, minTime, maxTime)
			if !ok || invoiceID == "" || accountID == "" || amountCents <= 0 {
				continue
			}
			eventID := "unlimited:" + invoiceID
			if !afterCursor(ts, eventID, hasCursor, afterTS, afterEventID) {
				continue
			}
			out = append(out, RecentPaymentEvent{
				EventID:       eventID,
				Kind:          PaymentEventKindUnlimitedInvoice,
				AccountID:     accountID,
				Rail:          PaymentRailUnlimitedCard,
				AmountCredits: amountCents * 10_000,
				Tier:          UnlimitedTier,
				EventType:     invoiceKind,
				Reference:     shortPaymentRef(invoiceID),
				OccurredAtUTC: ts.Format(time.RFC3339Nano),
				occurredAt:    ts,
			})
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("payment emails: iterate unlimited invoices: %w", err)
		}
		if rawCount < batchLimit {
			break
		}
		if len(out) >= wantLimit && pastBoundarySecond(lastTS, out) {
			break
		}
		hasRaw, rawTS, rawInv = 1, lastTS, lastInv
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
	runes := []rune(s)
	if len(runes) <= 32 {
		return s
	}
	return string(runes[:10]) + "..." + string(runes[len(runes)-6:])
}
