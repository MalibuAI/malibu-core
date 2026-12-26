package billing

import (
	"context"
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

	insertPrepaid("0xsender", "tx:0xdeadbeef1234567890", "acct_base_direct", "0xpayto", "0xdeadbeef1234567890", 9_000_000, "credited", ts(-40*time.Minute), ts(-40*time.Minute))
	insertPrepaid("0xsender", "tx:base_hd:0xabcdef1234567890:0xhdaddr", "acct_base_hd", "0xhdaddr", "base_hd:0xabcdef1234567890:0xhdaddr", 12_000_000, "credited", ts(-35*time.Minute), ts(-35*time.Minute))
	insertPrepaid("TAddr", "tx:tron_trc20:trontxid1234567890", "acct_tron", "TReceive", "tron_trc20:trontxid1234567890", 15_000_000, "credited", ts(-30*time.Minute), ts(-30*time.Minute))
	insertPrepaid("0xx402", "nonce_x402_1", "acct_x402", "0xpayto", "0x402hash", 5_000_000, "credited", ts(-25*time.Minute), ts(-25*time.Minute))

	// Excluded prepaid rows: fully refunded, pending, too old, too far in future.
	insertPrepaid("stripe", "tx:stripe:pi_full_refund", "acct_ref", "stripe", "stripe:pi_full_refund", 19_000_000, "credited", ts(-20*time.Minute), ts(-20*time.Minute))
	insertStripeMeta("pi_full_refund", "acct_ref", "checkout", 19_000_000, 19_000_000, ts(-20*time.Minute))
	insertPrepaid("0xsender", "tx:0xpending", "acct_pend", "0xpayto", "", 9_000_000, "pending", ts(-10*time.Minute), "")
	insertPrepaid("0xsender", "tx:0xtooold", "acct_old", "0xpayto", "0xtooold", 9_000_000, "credited", ts(-61*time.Minute), ts(-61*time.Minute))
	insertPrepaid("0xsender", "tx:0xfuture", "acct_fut", "0xpayto", "0xfuture", 9_000_000, "credited", ts(5*time.Minute), ts(5*time.Minute))

	// Plan events: subscribe/upgrade/renew included; cancel and old excluded.
	insertPlan("acct_p_sub", "subscribe", "starter", 9_000_000, ts(-20*time.Minute))
	insertPlan("acct_p_upg", "upgrade", "pro", 49_000_000, ts(-18*time.Minute))
	insertPlan("acct_p_ren", "renew", "builder", 19_000_000, ts(-16*time.Minute))
	insertPlan("acct_p_can", "cancel", "starter", 9_000_000, ts(-15*time.Minute))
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

	got, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 100, now)
	ok(t, err)

	wantIDs := []string{
		"prepaid:stripe:tx:stripe:pi_card_ok",
		"prepaid:stripe:tx:stripe:pi_ar_ok",
		"prepaid:stripe:tx:stripe:pi_partial_refund",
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
	if got[0].Kind != PaymentEventKindPrepaidTopUp || got[0].Rail != PaymentRailCard || got[0].Reference != "pi_card_ok" {
		t.Fatalf("card event = %+v", got[0])
	}
	if got[1].Kind != PaymentEventKindAutoRecharge || got[1].Rail != PaymentRailAutoRecharge || got[1].Reference != "pi_ar_ok" {
		t.Fatalf("auto_recharge event = %+v", got[1])
	}
	if got[4].Rail != PaymentRailBaseUSDC || got[4].Reference != "0xabcdef1234567890" {
		t.Fatalf("base_hd event = %+v", got[4])
	}
	if got[5].Rail != PaymentRailTronUSDT || got[5].Reference != "trontxid1234567890" {
		t.Fatalf("tron event = %+v", got[5])
	}
	if got[6].Rail != PaymentRailX402 {
		t.Fatalf("x402 event = %+v", got[6])
	}
	if got[10].AmountCredits != 29_000_000 || got[10].EventType != "monthly" || got[10].Rail != PaymentRailUnlimitedCard {
		t.Fatalf("unlimited monthly = %+v", got[10])
	}

	// Limit caps returned events.
	capped, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 3, now)
	ok(t, err)
	if len(capped) != 3 {
		t.Fatalf("capped len = %d, want 3", len(capped))
	}

	// Invalid maxAge rejected.
	if _, err := s.ListRecentPaymentEvents(ctx, 2*time.Minute, 10, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("too small maxAge err = %v", err)
	}
	if _, err := s.ListRecentPaymentEvents(ctx, 25*time.Hour, 10, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("too large maxAge err = %v", err)
	}

	// Verify EXPLAIN QUERY PLAN uses PK lookup for joins (no nested scan on prepaid_stripe_payments or plan_fee_revocations).
	assertNoScan := func(name, query, forbidden string) {
		t.Helper()
		rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, "2026-01-01T00:00:00Z", 100)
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
		if strings.Contains(joined, forbidden) {
			t.Fatalf("%s unexpected scan (%s): %s", name, forbidden, joined)
		}
		t.Logf("%s plan: %s", name, joined)
	}
	assertNoScan("prepaid_payments", `
		SELECT p.payer, p.nonce, COALESCE(sp.source, '') FROM prepaid_payments p
		  LEFT JOIN prepaid_stripe_payments sp
		    ON p.payer = 'stripe' AND p.nonce LIKE 'tx:stripe:%' AND sp.payment_intent_id = substr(p.nonce, 11)
		 WHERE p.status = 'credited' AND COALESCE(NULLIF(p.closed_at_utc, ''), p.created_at_utc) >= ?
		 LIMIT ?`, "SCAN sp")
	assertNoScan("unlimited_invoices", `
		SELECT i.stripe_invoice_id FROM unlimited_subscription_invoices i
		 WHERE i.invoice_kind IN ('monthly', 'annual', 'seat') AND i.amount_cents > 0 AND i.charge_id > 0 AND i.created_at_utc >= ?
		   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = i.charge_id)
		 LIMIT ?`, "SCAN r")
}

// Verify helper for unused warning is safe.
var _ = context.Background
