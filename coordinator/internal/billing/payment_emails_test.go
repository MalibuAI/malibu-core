package billing

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestListRecentPaymentEvents(t *testing.T) {
	s, ctx, now := uSetup(t)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	exec := func(q string, args ...any) int64 {
		t.Helper()
		res, err := s.db.ExecContext(ctx, q, args...)
		ok(t, err)
		id, _ := res.LastInsertId()
		return id
	}
	pre := func(p, n, a, h string, cr int64, st string, c, cl time.Duration) {
		var ca any
		if cl != 0 {
			ca = ts(cl)
		}
		exec(`INSERT INTO prepaid_payments (payer,nonce,account_id,pay_to,amount_credits,from_block,valid_before,status,tx_hash,created_at_utc,checked_at_utc,closed_at_utc) VALUES (?,?,?,?,?,1,9999999999,?,?,?,?,?)`, p, n, a, "0xd", cr, st, h, ts(c), ts(c), ca)
	}
	sm := func(pi, a, src string, cr, ref int64, at time.Duration) {
		exec(`INSERT INTO prepaid_stripe_payments (payment_intent_id,account_id,stripe_customer_id,checkout_session_id,source,credited_credits,refunded_credits,created_at_utc,updated_at_utc) VALUES (?,?,'cus_1','cs_1',?,?,?,?,?)`, pi, a, src, cr, ref, ts(at), ts(at))
	}
	disp := func(id, pi, a, st string, at time.Duration) {
		exec(`INSERT INTO prepaid_stripe_disputes (dispute_id,payment_intent_id,account_id,amount_credits,status,created_at_utc,updated_at_utc) VALUES (?,?,?,10000000,?,?,?)`, id, pi, a, st, ts(at), ts(at))
	}
	pl := func(a, ty, tier string, cr int64, at time.Duration) {
		exec(`INSERT INTO plan_events (account_id,event_type,tier,price_credits,committed_credits,created_at_utc) VALUES (?,?,?,?,?,?)`, a, ty, tier, cr, cr, ts(at))
	}
	unl := func(inv, sub, a, kind string, cents, cid int64, at time.Duration) {
		exec(`INSERT INTO unlimited_subscription_invoices (stripe_invoice_id,stripe_subscription_id,account_id,stripe_customer_id,charge_id,payment_intent_id,amount_cents,invoice_kind,created_at_utc) VALUES (?,?,?,'cus_u',?,?,?,?,?)`, inv, sub, a, cid, "pi_"+inv, cents, kind, ts(at))
	}
	m := time.Minute
	pre("stripe", "tx:stripe:pi_card_ok", "a1", "stripe:pi_card_ok", 19e6, "credited", -50*m, -49*m)
	sm("pi_card_ok", "a1", "checkout", 19e6, 0, -49*m)
	pre("stripe", "tx:stripe:pi_ar_ok", "a2", "stripe:pi_ar_ok", 25e6, "credited", -45*m, -44*m)
	sm("pi_ar_ok", "a2", "auto_recharge", 25e6, 0, -44*m)
	pre("stripe", "tx:stripe:pi_part", "a3", "stripe:pi_part", 10e6, "credited", -43*m, -42*m)
	sm("pi_part", "a3", "checkout", 10e6, 4e6, -42*m)
	pre("stripe", "tx:stripe:pi_won", "a4", "stripe:pi_won", 10e6, "credited", -41*m, -41*m)
	sm("pi_won", "a4", "checkout", 10e6, 0, -41*m)
	disp("dp_won", "pi_won", "a4", "won", -40*m)
	pre("0xs", "tx:0xdead", "b1", "0xdead", 9e6, "credited", -40*m, 0)
	pre("0xs", "tx:base_hd:0xabc:0xhd", "b2", "base_hd:0xabc:0xhd", 12e6, "credited", -35*m, -35*m)
	pre("TAddr", "tx:tron_trc20:trontx", "t1", "tron_trc20:trontx", 15e6, "credited", -30*m, -30*m)
	pre("0xx", "nonce_x1", "x1", "0x402h", 5e6, "credited", -25*m, -25*m)
	pre("stripe", "tx:stripe:pi_ref", "r1", "stripe:pi_ref", 19e6, "credited", -20*m, -20*m)
	sm("pi_ref", "r1", "checkout", 19e6, 19e6, -20*m)
	pre("stripe", "tx:stripe:pi_od", "o1", "stripe:pi_od", 10e6, "credited", -19*m, -19*m)
	sm("pi_od", "o1", "checkout", 10e6, 0, -19*m)
	disp("dp_open", "pi_od", "o1", "open", -18*m)
	pre("stripe", "tx:stripe:pi_ld", "l1", "stripe:pi_ld", 10e6, "credited", -17*m, -17*m)
	sm("pi_ld", "l1", "checkout", 10e6, 0, -17*m)
	disp("dp_lost", "pi_ld", "l1", "lost", -16*m)
	pre("0xs", "tx:0xpend", "p1", "", 9e6, "pending", -10*m, 0)
	pre("0xs", "tx:0xold", "o2", "0xold", 9e6, "credited", -61*m, -61*m)
	pre("0xs", "tx:0xfut", "f1", "0xfut", 9e6, "credited", 5*m, 5*m)
	pl("ps", "subscribe", "starter", 9e6, -20*m)
	pl("pu", "upgrade", "pro", 49e6, -18*m)
	pl("pr", "renew", "builder", 19e6, -16*m)
	pl("pc", "cancel", "starter", 9e6, -15*m)
	pl("px", "subscribe", "unlimited", 29e6, -14*m)
	pl("po", "subscribe", "starter", 9e6, -65*m)
	unl("in_m", "s1", "u1", "monthly", 2900, 101, -12*m)
	unl("in_a", "s2", "u2", "annual", 29000, 102, -10*m)
	unl("in_s", "s3", "u3", "seat", 1450, 103, -8*m)
	unl("in_t", "s4", "u4", "trial", 100, 104, -7*m)
	unl("in_z", "s5", "u5", "monthly", 2900, 0, -6*m)
	unl("in_o", "s6", "u6", "monthly", 2900, 105, -90*m)
	revCID := exec(`INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,agents,period_start_ms,period_end_ms,idempotency_key,created_at_utc,funding) VALUES ('ur','unlimited','subscribe','deepseek/deepseek-v4.1-flash',29000000,1,1000,2000,'stripe:in_r',?,'stripe_subscription')`, ts(-5*m))
	unl("in_r", "sr", "ur", "monthly", 2900, revCID, -5*m)
	exec(`INSERT INTO plan_fee_revocations (charge_id,account_id,reason,restore_credits,actor,idempotency_key,created_at_utc) VALUES (?,'ur','stripe_refund',0,'stripe_webhook','evt_r',?)`, revCID, ts(-4*m))

	want := []string{
		"prepaid:stripe:tx:stripe:pi_card_ok", "prepaid:stripe:tx:stripe:pi_ar_ok", "prepaid:stripe:tx:stripe:pi_part",
		"prepaid:stripe:tx:stripe:pi_won", "prepaid:0xs:tx:0xdead", "prepaid:0xs:tx:base_hd:0xabc:0xhd",
		"prepaid:TAddr:tx:tron_trc20:trontx", "prepaid:0xx:nonce_x1",
		"plan:1", "plan:2", "plan:3", "unlimited:in_m", "unlimited:in_a", "unlimited:in_s",
	}
	var got []string
	var cur PaymentEventCursor
	for {
		chunk, err := s.ListRecentPaymentEvents(ctx, 60*time.Minute, 4, cur, now)
		ok(t, err)
		for _, ev := range chunk {
			got = append(got, ev.EventID)
		}
		if len(chunk) < 4 {
			break
		}
		last := chunk[len(chunk)-1]
		pTS, err := time.Parse(time.RFC3339Nano, last.OccurredAtUTC)
		ok(t, err)
		cur = PaymentEventCursor{AfterTS: pTS, AfterEventID: last.EventID}
	}
	if len(got) != len(want) {
		t.Fatalf("got %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event[%d] = %s, want %s", i, got[i], want[i])
		}
	}
	for _, bad := range []struct {
		age time.Duration
		cur PaymentEventCursor
	}{{2 * time.Minute, PaymentEventCursor{}}, {25 * time.Hour, PaymentEventCursor{}}, {60 * time.Minute, PaymentEventCursor{AfterTS: now}}} {
		if _, err := s.ListRecentPaymentEvents(ctx, bad.age, 10, bad.cur, now); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("expected invalid input for %+v, got %v", bad, err)
		}
	}
	if shortPaymentRef(strings.Repeat("a", 40)) != "aaaaaaaaaa...aaaaaa" {
		t.Fatal("shortPaymentRef mismatch")
	}
	if compareEventOrder(now, "plan:9", now, "plan:10") >= 0 {
		t.Fatal("plan numeric tiebreak broken")
	}

	assertPlan := func(name, q string, args []any, forbidden ...string) {
		t.Helper()
		rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		ok(t, err)
		defer rows.Close()
		var p []string
		for rows.Next() {
			var a, b, c int
			var d string
			ok(t, rows.Scan(&a, &b, &c, &d))
			p = append(p, d)
		}
		joined := strings.Join(p, " | ")
		for _, f := range forbidden {
			if strings.Contains(joined, f) {
				t.Fatalf("%s forbidden %q: %s", name, f, joined)
			}
		}
	}
	args := []any{"2026-01-01T00:00:00Z", "2026-12-31T00:00:00Z", 100}
	assertPlan("prepaid", prepaidEventsSQL(), append(args, 0, "", "", ""), "SCAN p", "SCAN sp", "SCAN d")
	assertPlan("plans", `SELECT id FROM plan_events WHERE event_type IN ('subscribe','upgrade','renew') AND price_credits>0 AND LOWER(TRIM(tier))<>'unlimited' AND created_at_utc>=? AND created_at_utc<=? ORDER BY created_at_utc ASC,id ASC LIMIT ?`, args, "SCAN plan_events")
	assertPlan("unlimited", `SELECT i.stripe_invoice_id FROM unlimited_subscription_invoices i WHERE i.invoice_kind IN ('monthly','annual','seat') AND i.amount_cents>0 AND i.charge_id>0 AND i.created_at_utc>=? AND i.created_at_utc<=? AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=i.charge_id) ORDER BY i.created_at_utc ASC,i.stripe_invoice_id ASC LIMIT ?`, args, "SCAN i", "SCAN r")
}

func TestListRecentPaymentEventsSameSecondBurstAndMixedRFC3339(t *testing.T) {
	s, ctx, now := uSetup(t)
	ins := func(p, n, a, raw string) {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO prepaid_payments (payer,nonce,account_id,pay_to,amount_credits,from_block,valid_before,status,tx_hash,created_at_utc,checked_at_utc,closed_at_utc) VALUES (?,?,?,'0xp',1000000,1,9999999999,'credited',?,?,?,?)`, p, n, a, n, raw, raw, raw); err != nil {
			t.Fatal(err)
		}
	}
	collect := func(age time.Duration, lim int) []string {
		var ids []string
		var cur PaymentEventCursor
		for p := 0; p < 10; p++ {
			ch, err := s.ListRecentPaymentEvents(ctx, age, lim, cur, now)
			ok(t, err)
			for _, ev := range ch {
				ids = append(ids, ev.EventID)
			}
			if len(ch) < lim {
				break
			}
			last := ch[len(ch)-1]
			pTS, err := time.Parse(time.RFC3339Nano, last.OccurredAtUTC)
			ok(t, err)
			cur = PaymentEventCursor{AfterTS: pTS, AfterEventID: last.EventID}
		}
		return ids
	}
	base := now.Add(-10 * time.Minute).Truncate(time.Second)
	for i := 0; i < 250; i++ {
		ins("0xb", "tx:0xb"+string(rune('a'+(i%26)))+time.Duration(i).String(), "acct_b", base.Add(time.Duration(i*2)*time.Millisecond).Format(time.RFC3339Nano))
	}
	seen := map[string]bool{}
	for _, id := range collect(60*time.Minute, 100) {
		if seen[id] {
			t.Fatalf("dup %s", id)
		}
		seen[id] = true
	}
	if len(seen) != 250 {
		t.Fatalf("got %d burst events, want 250", len(seen))
	}
	sec := now.Add(-3 * time.Minute).Truncate(time.Second)
	ins("0xm", "tx:0xm0", "acct_m", sec.Format(time.RFC3339))
	ins("0xm", "tx:0xm1", "acct_m", sec.Add(100*time.Millisecond).Format(time.RFC3339Nano))
	ins("0xm", "tx:0xm5", "acct_m", sec.Add(500*time.Millisecond).Format(time.RFC3339Nano))
	ins("0xm", "tx:0xm9", "acct_m", sec.Add(900*time.Millisecond).Format(time.RFC3339Nano))
	if got := strings.Join(collect(5*time.Minute, 2), ","); got != "prepaid:0xm:tx:0xm0,prepaid:0xm:tx:0xm1,prepaid:0xm:tx:0xm5,prepaid:0xm:tx:0xm9" {
		t.Fatalf("mixed RFC3339 order = %s", got)
	}
}
