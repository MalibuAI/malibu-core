package billing

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestListRecentPaymentEvents(t *testing.T) {
	s, ctx, now := uSetup(t)

	insertPrepaid := func(payer, nonce, acct, payTo, txHash string, credits int64, status, createdAt, closedAt string) {
		t.Helper()
		var closed any
		if closedAt != "" {
			closed = closedAt
		}
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
			VALUES (?, ?, ?, ?, ?, 1, 9999999999, ?, ?, ?, ?, ?)`,
			payer, nonce, acct, payTo, credits, status, txHash, createdAt, createdAt, closed); err != nil {
			t.Fatalf("insert prepaid %s/%s: %v", payer, nonce, err)
		}
	}
	insertStripeMeta := func(pi, acct, source string, credited, refunded int64, at string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, stripe_customer_id, checkout_session_id, source, credited_credits, refunded_credits, created_at_utc, updated_at_utc)
			VALUES (?, ?, 'cus_1', 'cs_1', ?, ?, ?, ?, ?)`,
			pi, acct, source, credited, refunded, at, at); err != nil {
			t.Fatalf("insert stripe meta %s: %v", pi, err)
		}
	}
	insertDispute := func(disputeID, pi, acct, status, at string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO prepaid_stripe_disputes (dispute_id, payment_intent_id, account_id, amount_credits, status, created_at_utc, updated_at_utc)
			VALUES (?, ?, ?, 10000000, ?, ?, ?)`,
			disputeID, pi, acct, status, at, at); err != nil {
			t.Fatalf("insert dispute %s: %v", disputeID, err)
		}
	}
	insertPlan := func(acct, evType, tier string, credits int64, at string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc)
			VALUES (?, ?, ?, ?, ?, ?)`,
			acct, evType, tier, credits, credits, at); err != nil {
			t.Fatalf("insert plan %s: %v", acct, err)
		}
	}
	insertUnlimited := func(inv, sub, acct, kind string, cents int64, chargeID int64, at string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, invoice_kind, created_at_utc)
			VALUES (?, ?, ?, 'cus_u', ?, ?, ?, ?, ?)`,
			inv, sub, acct, chargeID, "pi_"+inv, cents, kind, at); err != nil {
			t.Fatalf("insert unlimited %s: %v", inv, err)
		}
	}

	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }

	// Included prepaid rows across every rail.
	insertPrepaid("stripe", "tx:stripe:pi_card_ok", "acct_card", "stripe", "stripe:pi_card_ok", 19_000_000, "credited", ts(-50*time.Minute), ts(-49*time.Minute))
	insertStripeMeta("pi_card_ok", "acct_card", "checkout", 19_000_000, 0, ts(-49*time.Minute))

	insertPrepaid("stripe", "tx:stripe:pi_ar_ok", "acct_ar", "stripe", "stripe:pi_ar_ok", 25_000_000, "credited", ts(-45*time.Minute), ts(-44*time.Minute))
	insertStripeMeta("pi_ar_ok", "acct_ar", "auto_recharge", 25_000_000, 0, ts(-44*time.Minute))

	insertPrepaid("stripe", "tx:stripe:pi_partial_refund", "acct_part", "stripe", "stripe:pi_partial_refund", 10_000_000, "credited", ts(-43*time.Minute), ts(-42*time.Minute))
	insertStripeMeta("pi_partial_refund", "acct_part", "checkout", 10_000_000, 4_000_000, ts(-42*time.Minute))

	// Won dispute stays included.
	insertPrepaid("stripe", "tx:stripe:pi_won_dispute", "acct_won", "stripe", "stripe:pi_won_dispute", 10_000_000, "credited", ts(-41*time.Minute), ts(-41*time.Minute))
	insertStripeMeta("pi_won_dispute", "acct_won", "checkout", 10_000_000, 0, ts(-41*time.Minute))
	insertDispute("dp_won", "pi_won_dispute", "acct_won", "won", ts(-40*time.Minute))

	// NULL closed_at_utc falls back to created_at_utc.
	insertPrepaid("0xsender", "tx:0xdeadbeef1234567890", "acct_base_direct", "0xpayto", "0xdeadbeef1234567890", 9_000_000, "credited", ts(-40*time.Minute), "")
	insertPrepaid("0xsender", "tx:base_hd:0xabcdef1234567890:0xhdaddr", "acct_base_hd", "0xhdaddr", "base_hd:0xabcdef1234567890:0xhdaddr", 12_000_000, "credited", ts(-35*time.Minute), ts(-35*time.Minute))
	insertPrepaid("TAddr", "tx:tron_trc20:trontxid1234567890", "acct_tron", "TReceive", "tron_trc20:trontxid1234567890", 15_000_000, "credited", ts(-30*time.Minute), ts(-30*time.Minute))
	insertPrepaid("0xx402", "nonce_x402_1", "acct_x402", "0xpayto", "0x402hash", 5_000_000, "credited", ts(-25*time.Minute), ts(-25*time.Minute))

	// Excluded prepaid rows: fully refunded, open/lost disputed, pending, too old, too far in future.
	insertPrepaid("stripe", "tx:stripe:pi_full_refund", "acct_ref", "stripe", "stripe:pi_full_refund", 19_000_000, "credited", ts(-20*time.Minute), ts(-20*time.Minute))
	insertStripeMeta("pi_full_refund", "acct_ref", "checkout", 19_000_000, 19_000_000, ts(-20*time.Minute))
	insertPrepaid("stripe", "tx:stripe:pi_open_dispute", "acct_od", "stripe", "stripe:pi_open_dispute", 10_000_000, "credited", ts(-19*time.Minute), ts(-19*time.Minute))
	insertStripeMeta("pi_open_dispute", "acct_od", "checkout", 10_000_000, 0, ts(-19*time.Minute))
	insertDispute("dp_open", "pi_open_dispute", "acct_od", "open", ts(-18*time.Minute))
	insertPrepaid("stripe", "tx:stripe:pi_lost_dispute", "acct_ld", "stripe", "stripe:pi_lost_dispute", 10_000_000, "credited", ts(-17*time.Minute), ts(-17*time.Minute))
	insertStripeMeta("pi_lost_dispute", "acct_ld", "checkout", 10_000_000, 0, ts(-17*time.Minute))
	insertDispute("dp_lost", "pi_lost_dispute", "acct_ld", "lost", ts(-16*time.Minute))
	insertPrepaid("0xsender", "tx:0xpending", "acct_pend", "0xpayto", "", 9_000_000, "pending", ts(-10*time.Minute), "")
	insertPrepaid("0xsender", "tx:0xtooold", "acct_old", "0xpayto", "0xtooold", 9_000_000, "credited", ts(-61*time.Minute), ts(-61*time.Minute))
	insertPrepaid("0xsender", "tx:0xfuture", "acct_fut", "0xpayto", "0xfuture", 9_000_000, "credited", ts(5*time.Minute), ts(5*time.Minute))

	// Plan events: subscribe/upgrade/renew included; cancel, unlimited, and old excluded.
	insertPlan("acct_p_sub", "subscribe", "starter", 9_000_000, ts(-20*time.Minute))
	insertPlan("acct_p_upg", "upgrade", "pro", 49_000_000, ts(-18*time.Minute))
	insertPlan("acct_p_ren", "renew", "builder", 19_000_000, ts(-16*time.Minute))
	insertPlan("acct_p_can", "cancel", "starter", 9_000_000, ts(-15*time.Minute))
	insertPlan("acct_p_unl", "subscribe", "unlimited", 29_000_000, ts(-14*time.Minute))
	insertPlan("acct_p_old", "subscribe", "starter", 9_000_000, ts(-65*time.Minute))

	// Unlimited invoices: monthly/annual/seat included; trial, zero-charge, revoked, old excluded.
	insertUnlimited("in_monthly", "sub_1", "acct_u_m", "monthly", 2900, 101, ts(-12*time.Minute))
	insertUnlimited("in_annual", "sub_2", "acct_u_a", "annual", 29000, 102, ts(-10*time.Minute))
	insertUnlimited("in_seat", "sub_3", "acct_u_s", "seat", 1450, 103, ts(-8*time.Minute))
	insertUnlimited("in_trial", "sub_4", "acct_u_t", "trial", 100, 104, ts(-7*time.Minute))
	insertUnlimited("in_zero_charge", "sub_5", "acct_u_z", "monthly", 2900, 0, ts(-6*time.Minute))
	insertUnlimited("in_old", "sub_6", "acct_u_old", "monthly", 2900, 105, ts(-90*time.Minute))

	// Insert revoked unlimited charge.
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc, funding)
		VALUES ('acct_u_rev', 'unlimited', 'subscribe', 'deepseek/deepseek-v4.1-flash', 29000000, 1, 1000, 2000, 'stripe:in_rev', ?, 'stripe_subscription')`,
		ts(-5*time.Minute))
	ok(t, err)
	revChargeID, err := res.LastInsertId()
	ok(t, err)
	insertUnlimited("in_rev", "sub_rev", "acct_u_rev", "monthly", 2900, revChargeID, ts(-5*time.Minute))
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc)
		VALUES (?, 'acct_u_rev', 'stripe_refund', 0, 'stripe_webhook', 'evt_rev', ?)`, revChargeID, ts(-4*time.Minute)); err != nil {
		t.Fatal(err)
	}

	got, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 100, PaymentEventCursor{}, now)
	ok(t, err)

	wantIDs := []string{
		"prepaid:stripe:tx:stripe:pi_card_ok",
		"prepaid:stripe:tx:stripe:pi_ar_ok",
		"prepaid:stripe:tx:stripe:pi_partial_refund",
		"prepaid:stripe:tx:stripe:pi_won_dispute",
		"prepaid:0xsender:tx:0xdeadbeef1234567890",
		"prepaid:0xsender:tx:base_hd:0xabcdef1234567890:0xhdaddr",
		"prepaid:TAddr:tx:tron_trc20:trontxid1234567890",
		"prepaid:0xx402:nonce_x402_1",
		"plan:1",
		"plan:2",
		"plan:3",
		"unlimited:in_monthly",
		"unlimited:in_annual",
		"unlimited:in_seat",
	}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d events (%+v), want %d", len(got), got, len(wantIDs))
	}
	for i, want := range wantIDs {
		if got[i].EventID != want {
			t.Fatalf("event[%d] = %s, want %s", i, got[i].EventID, want)
		}
	}

	// Cursor pagination walks all events in chunks of 4 with zero gaps or duplicates.
	var paged []string
	var cur PaymentEventCursor
	for {
		chunk, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 4, cur, now)
		ok(t, err)
		if len(chunk) == 0 {
			break
		}
		for _, ev := range chunk {
			paged = append(paged, ev.EventID)
		}
		if len(chunk) < 4 {
			break
		}
		last := chunk[len(chunk)-1]
		tsParsed, err := time.Parse(time.RFC3339Nano, last.OccurredAtUTC)
		ok(t, err)
		cur = PaymentEventCursor{AfterTS: tsParsed, AfterEventID: last.EventID}
	}
	if len(paged) != len(wantIDs) {
		t.Fatalf("paged len = %d (%v), want %d", len(paged), paged, len(wantIDs))
	}
	for i, want := range wantIDs {
		if paged[i] != want {
			t.Fatalf("paged[%d] = %s, want %s", i, paged[i], want)
		}
	}

	// Invalid inputs rejected.
	if _, err := s.ListRecentPaymentEvents(ctx, 2*time.Minute, 10, PaymentEventCursor{}, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("too small maxAge err = %v", err)
	}
	if _, err := s.ListRecentPaymentEvents(ctx, 25*time.Hour, 10, PaymentEventCursor{}, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("too large maxAge err = %v", err)
	}
	if _, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 10, PaymentEventCursor{AfterTS: now}, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("half cursor err = %v", err)
	}

	// shortPaymentRef truncates long strings cleanly.
	if got := shortPaymentRef(strings.Repeat("a", 40)); got != "aaaaaaaaaa...aaaaaa" {
		t.Fatalf("shortPaymentRef = %q", got)
	}

	// Verify EXPLAIN QUERY PLAN uses indexes for ALL 3 queries and ALL joins (no full table SCANs).
	assertNoForbidden := func(name, query string, args []any, forbidden ...string) {
		t.Helper()
		rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		ok(t, err)
		defer rows.Close()
		var plans []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			ok(t, rows.Scan(&id, &parent, &notused, &detail))
			plans = append(plans, detail)
		}
		joined := strings.Join(plans, " | ")
		for _, f := range forbidden {
			if strings.Contains(joined, f) {
				t.Fatalf("%s unexpected plan token %q: %s", name, f, joined)
			}
		}
		t.Logf("%s plan: %s", name, joined)
	}
	planArgs := []any{"2026-01-01T00:00:00Z", "2026-12-31T00:00:00Z", 100}
	assertNoForbidden("prepaid_payments", `
		SELECT p.payer, p.nonce, COALESCE(sp.source, '') FROM prepaid_payments p
		  LEFT JOIN prepaid_stripe_payments sp
		    ON p.payer = 'stripe' AND p.nonce LIKE 'tx:stripe:%' AND sp.payment_intent_id = substr(p.nonce, 11)
		 WHERE p.status = 'credited' AND p.closed_at_utc IS NOT NULL AND p.closed_at_utc <> ''
		   AND p.closed_at_utc >= ?1 AND p.closed_at_utc <= ?2 AND p.amount_credits > 0
		   AND NOT (p.payer = 'stripe' AND sp.payment_intent_id IS NOT NULL AND EXISTS (
		       SELECT 1 FROM prepaid_stripe_disputes d
		        WHERE d.account_id = p.account_id AND d.payment_intent_id = sp.payment_intent_id AND d.status IN ('open', 'lost')))
		 UNION ALL
		SELECT p.payer, p.nonce, COALESCE(sp.source, '') FROM prepaid_payments p
		  LEFT JOIN prepaid_stripe_payments sp
		    ON p.payer = 'stripe' AND p.nonce LIKE 'tx:stripe:%' AND sp.payment_intent_id = substr(p.nonce, 11)
		 WHERE p.status = 'credited' AND (p.closed_at_utc IS NULL OR p.closed_at_utc = '')
		   AND p.created_at_utc >= ?1 AND p.created_at_utc <= ?2 AND p.amount_credits > 0
		 ORDER BY 1, 2 LIMIT ?3`, planArgs, "SCAN p", "SCAN sp", "SCAN d")
	assertNoForbidden("plan_events", `
		SELECT id, account_id FROM plan_events
		 WHERE event_type IN ('subscribe', 'upgrade', 'renew') AND price_credits > 0 AND LOWER(TRIM(tier)) <> 'unlimited'
		   AND created_at_utc >= ? AND created_at_utc <= ?
		 ORDER BY created_at_utc ASC, id ASC LIMIT ?`, planArgs, "SCAN plan_events")
	assertNoForbidden("unlimited_invoices", `
		SELECT i.stripe_invoice_id FROM unlimited_subscription_invoices i
		 WHERE i.invoice_kind IN ('monthly', 'annual', 'seat') AND i.amount_cents > 0 AND i.charge_id > 0
		   AND i.created_at_utc >= ? AND i.created_at_utc <= ?
		   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = i.charge_id)
		 ORDER BY i.created_at_utc ASC, i.stripe_invoice_id ASC LIMIT ?`, planArgs, "SCAN i", "SCAN r")
}

func TestListRecentPaymentEventsSameSecondBurst(t *testing.T) {
	s, ctx, now := uSetup(t)
	base := now.Add(-10 * time.Minute).Truncate(time.Second)

	// Insert 250 prepaid rows inside the same 500ms burst window to prove
	// pagination never stalls past sqlLimit (200 at limit=100).
	for i := 0; i < 250; i++ {
		ts := base.Add(time.Duration(i*2) * time.Millisecond).Format(time.RFC3339Nano)
		nonce := "tx:0xburst" + string(rune('a'+(i%26))) + time.Duration(i).String()
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
			VALUES ('0xburst', ?, 'acct_burst', '0xpayto', 1000000, 1, 9999999999, 'credited', ?, ?, ?, ?)`,
			nonce, nonce, ts, ts, ts); err != nil {
			t.Fatalf("insert burst %d: %v", i, err)
		}
	}

	seen := map[string]bool{}
	var cur PaymentEventCursor
	pages := 0
	for {
		pages++
		if pages > 10 {
			t.Fatalf("pagination did not terminate after %d pages (got %d unique)", pages, len(seen))
		}
		chunk, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 100, cur, now)
		ok(t, err)
		if len(chunk) == 0 {
			break
		}
		for _, ev := range chunk {
			if seen[ev.EventID] {
				t.Fatalf("duplicate event across pages: %s", ev.EventID)
			}
			seen[ev.EventID] = true
		}
		if len(chunk) < 100 {
			break
		}
		last := chunk[len(chunk)-1]
		tsParsed, err := time.Parse(time.RFC3339Nano, last.OccurredAtUTC)
		ok(t, err)
		cur = PaymentEventCursor{AfterTS: tsParsed, AfterEventID: last.EventID}
	}
	if len(seen) != 250 {
		t.Fatalf("got %d unique burst events across %d pages, want 250", len(seen), pages)
	}
}

func TestListRecentPaymentEventsMixedRFC3339Ordering(t *testing.T) {
	s, ctx, now := uSetup(t)
	sec := now.Add(-5 * time.Minute).Truncate(time.Second)

	// Insert mixed Z and fractional-second timestamps in the exact same second
	// (where ASCII '.' < 'Z' disagrees with chronological order).
	inputs := []struct {
		nonce string
		rawTS string
	}{
		{"tx:0xmix_000", sec.Format(time.RFC3339)},                                 // ...00Z (chronologically 1st, ASCII last)
		{"tx:0xmix_100", sec.Add(100 * time.Millisecond).Format(time.RFC3339Nano)}, // ...00.1Z (2nd)
		{"tx:0xmix_500", sec.Add(500 * time.Millisecond).Format(time.RFC3339Nano)}, // ...00.5Z (3rd)
		{"tx:0xmix_900", sec.Add(900 * time.Millisecond).Format(time.RFC3339Nano)}, // ...00.9Z (4th)
	}
	for _, in := range inputs {
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
			VALUES ('0xmix', ?, 'acct_mix', '0xpayto', 1000000, 1, 9999999999, 'credited', ?, ?, ?, ?)`,
			in.nonce, in.nonce, in.rawTS, in.rawTS, in.rawTS); err != nil {
			t.Fatal(err)
		}
	}

	var got []string
	var cur PaymentEventCursor
	for {
		chunk, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 2, cur, now)
		ok(t, err)
		if len(chunk) == 0 {
			break
		}
		for _, ev := range chunk {
			got = append(got, ev.EventID)
		}
		if len(chunk) < 2 {
			break
		}
		last := chunk[len(chunk)-1]
		tsParsed, err := time.Parse(time.RFC3339Nano, last.OccurredAtUTC)
		ok(t, err)
		cur = PaymentEventCursor{AfterTS: tsParsed, AfterEventID: last.EventID}
	}
	want := []string{
		"prepaid:0xmix:tx:0xmix_000",
		"prepaid:0xmix:tx:0xmix_100",
		"prepaid:0xmix:tx:0xmix_500",
		"prepaid:0xmix:tx:0xmix_900",
	}
	if len(got) != len(want) {
		t.Fatalf("mixed RFC3339 got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mixed RFC3339[%d] = %s, want %s (full=%v)", i, got[i], want[i], got)
		}
	}
}
