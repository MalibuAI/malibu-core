package billing

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRecentPaymentMaxAge = 60 * time.Minute
	minRecentPaymentMaxAge     = 5 * time.Minute
	maxRecentPaymentMaxAge     = 20 * time.Hour // 1200m leaves 4h margin inside Resend's 24h Idempotency-Key window.
	defaultRecentPaymentLimit  = 100
	maxRecentPaymentLimit      = 500
	recentPaymentFutureSkew    = 2 * time.Minute
	sqlTimestampBuffer         = 2 * time.Second
	maxPaymentScanBatches      = 25
)

const (
	PaymentEventKindPrepaidTopUp     = "prepaid_topup"
	PaymentEventKindAutoRecharge     = "auto_recharge"
	PaymentEventKindMalibuPlan       = "malibu_plan"
	PaymentEventKindUnlimitedInvoice = "unlimited_invoice"
	PaymentEventKindBuyerGift        = "buyer_gift"
)

const (
	PaymentRailCard          = "card"
	PaymentRailAutoRecharge  = "auto_recharge"
	PaymentRailBaseUSDC      = "base_usdc"
	PaymentRailTronUSDT      = "tron_usdt"
	PaymentRailX402          = "x402"
	PaymentRailPlanBalance   = "plan_balance"
	PaymentRailUnlimitedCard = "unlimited_card"
	PaymentRailWallet        = "wallet"
	PaymentRailGift          = "gift"
)

// RecentPaymentEvent is one non-PII payment record for confirmation emails (1 USD = 1_000_000 credits).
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
	// GiftOffer is the gift a buyer_gift account can still get, if any.
	GiftOffer *BuyerGiftOffer `json:"gift_offer,omitempty"`

	occurredAt time.Time
}

// PaymentEventCursor advances pagination strictly past (AfterTS, AfterEventID).
type PaymentEventCursor struct {
	AfterTS      time.Time
	AfterEventID string
}

const paymentEmailIndexesSQL = `
CREATE INDEX IF NOT EXISTS idx_prepaid_payments_credited_closed_ts ON prepaid_payments(closed_at_utc, payer, nonce) WHERE status = 'credited' AND closed_at_utc IS NOT NULL AND closed_at_utc <> '';
CREATE INDEX IF NOT EXISTS idx_prepaid_payments_credited_created_ts ON prepaid_payments(created_at_utc, payer, nonce) WHERE status = 'credited' AND (closed_at_utc IS NULL OR closed_at_utc = '');
CREATE INDEX IF NOT EXISTS idx_plan_events_recent_ts ON plan_events(created_at_utc, id) WHERE event_type IN ('subscribe', 'upgrade', 'renew');
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_recent_ts ON unlimited_subscription_invoices(created_at_utc, stripe_invoice_id) WHERE invoice_kind IN ('monthly', 'annual', 'seat') AND amount_cents > 0 AND charge_id > 0;`

func (s *Store) ensurePaymentEmailIndexes(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, paymentEmailIndexesSQL); err != nil {
		return fmt.Errorf("payment emails: create indexes: %w", err)
	}
	return nil
}

// ListRecentPaymentEvents returns first buyer gifts, credited prepaid top-ups, Malibu Plans, and paid
// Unlimited invoices (excluding $1 trials, revoked charges, full refunds, and
// open/lost disputes) in [now - maxAge, now + 2m], strictly past cursor. Uses s.reader() only.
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
	minTime, maxTime := nowUTC.Add(-maxAge), nowUTC.Add(recentPaymentFutureSkew)
	hasCursor := !cursor.AfterTS.IsZero()
	afterTS, afterEventID := cursor.AfterTS.UTC(), strings.TrimSpace(cursor.AfterEventID)
	lower := minTime
	if hasCursor && afterTS.After(lower) {
		lower = afterTS
	}
	sqlCutoff, sqlUpper := lower.Add(-sqlTimestampBuffer).Format(time.RFC3339), maxTime.Add(sqlTimestampBuffer).Format(time.RFC3339)
	batchLimit := min(max(limit*2, 200), 500)
	r := s.reader()
	accept := func(rawTS, acct, evID string, amt int64) (time.Time, bool) {
		ts, ok := parseWindowTime(rawTS, minTime, maxTime)
		return ts, ok && acct != "" && amt > 0 && (!hasCursor || compareEventOrder(ts, evID, afterTS, afterEventID) > 0)
	}

	prepaid, pTrunc, pFloor, err := scanKeysetPrepaid(ctx, r, sqlCutoff, sqlUpper, limit, batchLimit, accept)
	if err != nil {
		return nil, err
	}
	plans, plTrunc, plFloor, err := scanKeysetPlans(ctx, r, sqlCutoff, sqlUpper, limit, batchLimit, accept)
	if err != nil {
		return nil, err
	}
	unlimited, uTrunc, uFloor, err := scanKeysetUnlimited(ctx, r, sqlCutoff, sqlUpper, limit, batchLimit, accept)
	if err != nil {
		return nil, err
	}
	gifts, gTrunc, gFloor, err := s.scanBuyerGiftEvents(ctx, r, sqlCutoff, sqlUpper, nowUTC, accept)
	if err != nil {
		return nil, err
	}

	var hasCapFloor bool
	var capFloor time.Time
	for _, sc := range []struct {
		trunc bool
		floor time.Time
	}{{pTrunc, pFloor}, {plTrunc, plFloor}, {uTrunc, uFloor}, {gTrunc, gFloor}} {
		if sc.trunc && (!hasCapFloor || sc.floor.Before(capFloor)) {
			hasCapFloor, capFloor = true, sc.floor
		}
	}

	out := make([]RecentPaymentEvent, 0, len(prepaid)+len(plans)+len(unlimited)+len(gifts))
	out = append(out, prepaid...)
	out = append(out, plans...)
	out = append(out, unlimited...)
	out = append(out, gifts...)
	if hasCapFloor {
		filtered := out[:0]
		for _, ev := range out {
			if !ev.occurredAt.After(capFloor) {
				filtered = append(filtered, ev)
			}
		}
		out = filtered
	}
	sort.Slice(out, func(i, j int) bool {
		return compareEventOrder(out[i].occurredAt, out[i].EventID, out[j].occurredAt, out[j].EventID) < 0
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func compareEventOrder(aTS time.Time, aID string, bTS time.Time, bID string) int {
	if !aTS.Equal(bTS) {
		if aTS.Before(bTS) {
			return -1
		}
		return 1
	}
	// Compare plan:<n> numerically so Go ordering matches SQL ORDER BY id ASC.
	if strings.HasPrefix(aID, "plan:") && strings.HasPrefix(bID, "plan:") {
		if ai, e1 := strconv.ParseInt(strings.TrimPrefix(aID, "plan:"), 10, 64); e1 == nil {
			if bi, e2 := strconv.ParseInt(strings.TrimPrefix(bID, "plan:"), 10, 64); e2 == nil {
				if ai < bi {
					return -1
				}
				if ai > bi {
					return 1
				}
				return 0
			}
		}
	}
	return strings.Compare(aID, bID)
}

type acceptFn func(rawTS, acct, evID string, amt int64) (time.Time, bool)

func doneBatch(rawCount, batchLimit, wantLimit int, lastTS string, out []RecentPaymentEvent) bool {
	if rawCount < batchLimit {
		return true
	}
	last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(lastTS))
	if err != nil || len(out) < wantLimit {
		return false
	}
	var maxSeen time.Time
	for _, ev := range out {
		if ev.occurredAt.After(maxSeen) {
			maxSeen = ev.occurredAt
		}
	}
	return last.UTC().After(maxSeen.UTC().Truncate(time.Second).Add(sqlTimestampBuffer))
}

func prepaidEventsSQL() string {
	b := func(c, w string) string {
		return `SELECT p.payer,p.nonce,p.account_id,p.amount_credits,p.tx_hash,p.` + c + ` AS occurred_at_utc,COALESCE(sp.source,''),(p.payer='stripe' AND EXISTS (SELECT 1 FROM plan_fee_charges f WHERE f.account_id=p.account_id AND f.tier='unlimited' AND f.idempotency_key='` + unlimitedPaymentKeyPrefix + `'||sp.payment_intent_id)) FROM prepaid_payments p LEFT JOIN prepaid_stripe_payments sp ON p.payer='stripe' AND p.nonce LIKE 'tx:stripe:%' AND sp.payment_intent_id=substr(p.nonce,11) WHERE p.status='credited' AND ` + w + ` AND p.` + c + `>=?1 AND p.` + c + `<=?2 AND p.amount_credits>0 AND (?4=0 OR p.` + c + `>?5 OR (p.` + c + `=?5 AND (p.payer>?6 OR (p.payer=?6 AND p.nonce>?7)))) AND NOT (p.payer='stripe' AND sp.payment_intent_id IS NOT NULL AND sp.credited_credits>0 AND sp.refunded_credits>=sp.credited_credits) AND NOT (p.payer='stripe' AND sp.payment_intent_id IS NOT NULL AND EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id=p.account_id AND d.payment_intent_id=sp.payment_intent_id AND d.status IN ('open','lost')))`
	}
	return b("closed_at_utc", "p.closed_at_utc IS NOT NULL AND p.closed_at_utc<>''") + ` UNION ALL ` + b("created_at_utc", "(p.closed_at_utc IS NULL OR p.closed_at_utc='')") + ` ORDER BY occurred_at_utc ASC,payer ASC,nonce ASC LIMIT ?3`
}

func cappedFloor(out []RecentPaymentEvent) time.Time {
	var maxTS time.Time
	for _, ev := range out {
		if ev.occurredAt.After(maxTS) {
			maxTS = ev.occurredAt
		}
	}
	return maxTS
}

func scanKeysetPrepaid(ctx context.Context, db allowanceDB, sqlCutoff, sqlUpper string, wantLimit, batchLimit int, accept acceptFn) ([]RecentPaymentEvent, bool, time.Time, error) {
	q := prepaidEventsSQL()
	var out []RecentPaymentEvent
	hasRaw, rawTS, rawPayer, rawNonce := 0, "", "", ""
	for batch := range maxPaymentScanBatches {
		rows, err := db.QueryContext(ctx, q, sqlCutoff, sqlUpper, batchLimit, hasRaw, rawTS, rawPayer, rawNonce)
		if err != nil {
			return nil, false, time.Time{}, fmt.Errorf("payment emails: query prepaid: %w", err)
		}
		n, lastTS, lastPayer, lastNonce := 0, "", "", ""
		for rows.Next() {
			var payer, nonce, acct, txHash, tsRaw, src string
			var amt int64
			var boughtPeriod bool
			if err := rows.Scan(&payer, &nonce, &acct, &amt, &txHash, &tsRaw, &src, &boughtPeriod); err != nil {
				_ = rows.Close()
				return nil, false, time.Time{}, fmt.Errorf("payment emails: scan prepaid: %w", err)
			}
			n++
			lastTS, lastPayer, lastNonce = tsRaw, payer, nonce
			evID := "prepaid:" + payer + ":" + nonce
			if ts, ok := accept(tsRaw, acct, evID, amt); ok {
				kind, rail, ref := classifyPrepaidPayment(payer, nonce, txHash, src)
				ev := RecentPaymentEvent{EventID: evID, Kind: kind, AccountID: acct, Rail: rail, AmountCredits: amt, Reference: ref, OccurredAtUTC: ts.Format(time.RFC3339Nano), occurredAt: ts}
				if boughtPeriod {
					// One 30-day Unlimited period paid once by Alipay or WeChat Pay.
					ev.Kind, ev.Rail, ev.Tier, ev.EventType = PaymentEventKindUnlimitedInvoice, PaymentRailWallet, UnlimitedTier, "period"
				}
				out = append(out, ev)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, false, time.Time{}, fmt.Errorf("payment emails: iterate prepaid: %w", err)
		}
		if doneBatch(n, batchLimit, wantLimit, lastTS, out) {
			break
		}
		if batch == maxPaymentScanBatches-1 {
			if len(out) == 0 {
				return nil, false, time.Time{}, fmt.Errorf("payment emails: prepaid scan exceeded %d-batch cap with 0 events", maxPaymentScanBatches)
			}
			log.Printf("payment emails: prepaid scan reached %d-batch cap (collected=%d)", maxPaymentScanBatches, len(out))
			return out, true, cappedFloor(out), nil
		}
		hasRaw, rawTS, rawPayer, rawNonce = 1, lastTS, lastPayer, lastNonce
	}
	return out, false, time.Time{}, nil
}

func scanKeysetPlans(ctx context.Context, db allowanceDB, sqlCutoff, sqlUpper string, wantLimit, batchLimit int, accept acceptFn) ([]RecentPaymentEvent, bool, time.Time, error) {
	const q = `SELECT id, account_id, event_type, tier, price_credits, created_at_utc FROM plan_events WHERE event_type IN ('subscribe', 'upgrade', 'renew') AND price_credits > 0 AND LOWER(TRIM(tier)) <> ?1 AND created_at_utc >= ?2 AND created_at_utc <= ?3 AND (?5 = 0 OR created_at_utc > ?6 OR (created_at_utc = ?6 AND id > ?7)) ORDER BY created_at_utc ASC, id ASC LIMIT ?4`
	var out []RecentPaymentEvent
	hasRaw, rawTS, rawID := 0, "", int64(0)
	for batch := range maxPaymentScanBatches {
		rows, err := db.QueryContext(ctx, q, UnlimitedTier, sqlCutoff, sqlUpper, batchLimit, hasRaw, rawTS, rawID)
		if err != nil {
			return nil, false, time.Time{}, fmt.Errorf("payment emails: query plans: %w", err)
		}
		n, lastTS, lastID := 0, "", int64(0)
		for rows.Next() {
			var id, amt int64
			var acct, evType, tier, tsRaw string
			if err := rows.Scan(&id, &acct, &evType, &tier, &amt, &tsRaw); err != nil {
				_ = rows.Close()
				return nil, false, time.Time{}, fmt.Errorf("payment emails: scan plan: %w", err)
			}
			n++
			lastTS, lastID = tsRaw, id
			idStr := strconv.FormatInt(id, 10)
			evID := "plan:" + idStr
			if ts, ok := accept(tsRaw, acct, evID, amt); ok {
				out = append(out, RecentPaymentEvent{EventID: evID, Kind: PaymentEventKindMalibuPlan, AccountID: acct, Rail: PaymentRailPlanBalance, AmountCredits: amt, Tier: strings.ToLower(strings.TrimSpace(tier)), EventType: evType, Reference: "PLAN-" + idStr, OccurredAtUTC: ts.Format(time.RFC3339Nano), occurredAt: ts})
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, false, time.Time{}, fmt.Errorf("payment emails: iterate plans: %w", err)
		}
		if doneBatch(n, batchLimit, wantLimit, lastTS, out) {
			break
		}
		if batch == maxPaymentScanBatches-1 {
			if len(out) == 0 {
				return nil, false, time.Time{}, fmt.Errorf("payment emails: plans scan exceeded %d-batch cap with 0 events", maxPaymentScanBatches)
			}
			log.Printf("payment emails: plans scan reached %d-batch cap (collected=%d)", maxPaymentScanBatches, len(out))
			return out, true, cappedFloor(out), nil
		}
		hasRaw, rawTS, rawID = 1, lastTS, lastID
	}
	return out, false, time.Time{}, nil
}

func scanKeysetUnlimited(ctx context.Context, db allowanceDB, sqlCutoff, sqlUpper string, wantLimit, batchLimit int, accept acceptFn) ([]RecentPaymentEvent, bool, time.Time, error) {
	const q = `SELECT i.stripe_invoice_id, i.account_id, i.invoice_kind, i.amount_cents, i.created_at_utc FROM unlimited_subscription_invoices i WHERE i.invoice_kind IN ('monthly', 'annual', 'seat') AND i.amount_cents > 0 AND i.charge_id > 0 AND i.created_at_utc >= ?1 AND i.created_at_utc <= ?2 AND (?4 = 0 OR i.created_at_utc > ?5 OR (i.created_at_utc = ?5 AND i.stripe_invoice_id > ?6)) AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = i.charge_id) ORDER BY i.created_at_utc ASC, i.stripe_invoice_id ASC LIMIT ?3`
	var out []RecentPaymentEvent
	hasRaw, rawTS, rawInv := 0, "", ""
	for batch := range maxPaymentScanBatches {
		rows, err := db.QueryContext(ctx, q, sqlCutoff, sqlUpper, batchLimit, hasRaw, rawTS, rawInv)
		if err != nil {
			return nil, false, time.Time{}, fmt.Errorf("payment emails: query unlimited: %w", err)
		}
		n, lastTS, lastInv := 0, "", ""
		for rows.Next() {
			var invID, acct, kind, tsRaw string
			var cents int64
			if err := rows.Scan(&invID, &acct, &kind, &cents, &tsRaw); err != nil {
				_ = rows.Close()
				return nil, false, time.Time{}, fmt.Errorf("payment emails: scan unlimited: %w", err)
			}
			n++
			lastTS, lastInv = tsRaw, invID
			evID := "unlimited:" + invID
			if invID != "" {
				if ts, ok := accept(tsRaw, acct, evID, cents*10_000); ok {
					out = append(out, RecentPaymentEvent{EventID: evID, Kind: PaymentEventKindUnlimitedInvoice, AccountID: acct, Rail: PaymentRailUnlimitedCard, AmountCredits: cents * 10_000, Tier: UnlimitedTier, EventType: kind, Reference: shortPaymentRef(invID), OccurredAtUTC: ts.Format(time.RFC3339Nano), occurredAt: ts})
				}
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, false, time.Time{}, fmt.Errorf("payment emails: iterate unlimited: %w", err)
		}
		if doneBatch(n, batchLimit, wantLimit, lastTS, out) {
			break
		}
		if batch == maxPaymentScanBatches-1 {
			if len(out) == 0 {
				return nil, false, time.Time{}, fmt.Errorf("payment emails: unlimited scan exceeded %d-batch cap with 0 events", maxPaymentScanBatches)
			}
			log.Printf("payment emails: unlimited scan reached %d-batch cap (collected=%d)", maxPaymentScanBatches, len(out))
			return out, true, cappedFloor(out), nil
		}
		hasRaw, rawTS, rawInv = 1, lastTS, lastInv
	}
	return out, false, time.Time{}, nil
}

func classifyPrepaidPayment(payer, nonce, txHash, stripeSource string) (kind, rail, ref string) {
	switch {
	case payer == stripePayerKey:
		ref = shortPaymentRef(strings.TrimPrefix(nonce, "tx:stripe:"))
		if stripeSource == "auto_recharge" {
			return PaymentEventKindAutoRecharge, PaymentRailAutoRecharge, ref
		}
		return PaymentEventKindPrepaidTopUp, PaymentRailCard, ref
	case strings.HasPrefix(nonce, "tx:tron_trc20:"):
		return PaymentEventKindPrepaidTopUp, PaymentRailTronUSDT, shortPaymentRef(strings.TrimPrefix(nonce, "tx:tron_trc20:"))
	case strings.HasPrefix(nonce, "tx:base_hd:"):
		rest, _, _ := strings.Cut(strings.TrimPrefix(nonce, "tx:base_hd:"), ":")
		return PaymentEventKindPrepaidTopUp, PaymentRailBaseUSDC, shortPaymentRef(rest)
	case strings.HasPrefix(nonce, "tx:"):
		return PaymentEventKindPrepaidTopUp, PaymentRailBaseUSDC, shortPaymentRef(strings.TrimPrefix(nonce, "tx:"))
	case txHash != "":
		return PaymentEventKindPrepaidTopUp, PaymentRailX402, shortPaymentRef(txHash)
	default:
		return PaymentEventKindPrepaidTopUp, PaymentRailX402, shortPaymentRef(nonce)
	}
}

func parseWindowTime(raw string, minTime, maxTime time.Time) (time.Time, bool) {
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, false
	}
	ts = ts.UTC()
	return ts, !ts.Before(minTime) && !ts.After(maxTime)
}

func shortPaymentRef(raw string) string {
	s := strings.TrimSpace(raw)
	runes := []rune(s)
	if len(runes) <= 32 {
		return s
	}
	return string(runes[:10]) + "..." + string(runes[len(runes)-6:])
}
