package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCardPaymentPauseEnd(t *testing.T) {
	h := func(hours ...float64) []int64 {
		var out []int64
		for _, v := range hours {
			out = append(out, int64(v*float64(time.Hour.Milliseconds())))
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		failures []int64
		want     int64
	}{
		{"three", h(100, 101, 102), 0},
		{"four", h(100, 101, 102, 103), h(127)[0]},
		{"four spread over exactly 24 hours", h(100, 110, 120, 124), 0},
		{"rolling window", h(100, 110, 120, 124, 125), h(149)[0]},
		{"one during the pause changes nothing", h(100, 101, 102, 103, 110), h(127)[0]},
		{"none of the first pause counts later", h(100, 101, 102, 103, 126, 128, 129, 130), h(127)[0]},
		{"a second pause", h(100, 101, 102, 103, 127, 128, 129, 130), h(154)[0]},
	} {
		if got := cardPaymentPauseEnd(tc.failures); got != tc.want {
			t.Errorf("%s: %d want %d", tc.name, got, tc.want)
		}
	}
}

func TestCardPaymentsPausedMessageRoundsUp(t *testing.T) {
	until := time.Date(2026, 12, 25, 14, 4, 1, 0, time.UTC)
	if got := (&CardPaymentsPausedError{Until: until}).Message(); got != "Too many card payments failed. You can pay by card again after 2026-12-25 14:05 UTC. Crypto top-ups still work" {
		t.Fatal(got)
	}
}

func TestCardPaymentFailuresPerAccount(t *testing.T) {
	s := openTestBillingStore(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	for a, c := range map[string]string{"acct_a": "cus_a", "acct_b": "cus_b"} {
		if _, err := s.BindStripeCustomer(ctx, a, c, t0); err != nil {
			t.Fatal(err)
		}
	}
	record := func(charge, customer, account string, at time.Time, want string) {
		t.Helper()
		if got, err := s.RecordCardPaymentFailure(ctx, CardPaymentFailure{ChargeID: charge, CustomerID: customer, AccountID: account, At: at}); err != nil || got != want {
			t.Fatalf("%s: %q %v, want %q", charge, got, err, want)
		}
	}
	until := func(account string, now time.Time) time.Time {
		t.Helper()
		err := s.CardPaymentsNotPaused(ctx, account, now)
		var p *CardPaymentsPausedError
		if err != nil && !errors.As(err, &p) {
			t.Fatal(err)
		}
		if p == nil {
			return time.Time{}
		}
		return p.Until
	}
	record("ch_1", "cus_a", "acct_a", t0, "acct_a")
	record("ch_1", "cus_a", "acct_a", t0.Add(time.Hour), "acct_a") // a repeated delivery
	record("ch_2", "cus_a", "", t0.Add(time.Minute), "acct_a")     // a subscription charge names no account
	record("ch_x", "cus_a", "acct_b", t0, "")                      // the two disagree
	record("ch_y", "cus_unknown", "", t0, "")
	record("ch_z", "", "acct_new", t0, "acct_new")
	record("ch_4", "cus_a", "acct_a", t0.Add(3*time.Minute), "acct_a")
	now := t0.Add(5 * time.Minute)
	if got := until("acct_a", now); !got.IsZero() {
		t.Fatalf("three charges paused until %v", got)
	}
	// Delivered late: the pause still counts from the last of the four.
	record("ch_3", "cus_a", "acct_a", t0.Add(2*time.Minute), "acct_a")
	end := t0.Add(3*time.Minute + CardPaymentPauseTTL)
	if got := until("acct_a", now); !got.Equal(end) {
		t.Fatalf("until %v want %v", got, end)
	}
	if !until("acct_a", end).IsZero() || until("acct_a", end.Add(-time.Second)).IsZero() || !until("acct_b", now).IsZero() {
		t.Fatal("the pause must end by itself and cover one account")
	}

	// Automatic payments do not end it; one the buyer made does.
	pay := func(pi, source string, at time.Time) {
		t.Helper()
		if _, err := s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi, AccountID: "acct_a", StripeCustomerID: "cus_a", Source: source, AmountCredits: 20_000_000}, at); err != nil {
			t.Fatal(err)
		}
	}
	invoice := func(id string, charge int, at time.Time) {
		t.Helper()
		if _, err := s.db.Exec(`INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, charge_id, payment_intent_id, amount_cents, created_at_utc) VALUES (?, 'sub_a', 'acct_a', ?, ?, 2900, ?)`, id, charge, "pi_"+id, at.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	invoice("in_first", 1, t0.Add(-30*24*time.Hour))
	invoice("in_renewal", 2, now)
	pay("pi_auto", "auto_recharge", now)
	if until("acct_a", now.Add(time.Minute)).IsZero() {
		t.Fatal("an automatic payment ended the pause")
	}
	pay("pi_typed", "checkout", now)
	if got := until("acct_a", now.Add(time.Minute)); !got.IsZero() {
		t.Fatalf("still paused until %v after a payment", got)
	}
	// Four failures from before the credit do not count, also when they arrive after it.
	for i, c := range []string{"ch_l1", "ch_l2", "ch_l3", "ch_l4"} {
		record(c, "cus_a", "acct_a", now.Add(-time.Duration(i+1)*time.Second), "acct_a")
	}
	if got := until("acct_a", now.Add(time.Minute)); !got.IsZero() {
		t.Fatalf("failures from before the payment paused until %v", got)
	}
	for i, c := range []string{"ch_5", "ch_6", "ch_7", "ch_8"} {
		record(c, "cus_a", "acct_a", now.Add(time.Duration(i+1)*time.Minute), "acct_a")
	}
	if until("acct_a", now.Add(time.Hour)).IsZero() {
		t.Fatal("four new failures must pause again")
	}
	if _, err := s.db.Exec(`UPDATE unlimited_subscription_invoices SET stripe_subscription_id='sub_b', created_at_utc=? WHERE stripe_invoice_id='in_renewal'`, now.Add(10*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if !until("acct_a", now.Add(time.Hour)).IsZero() {
		t.Fatal("the first payment of a new subscription must end the pause")
	}
}
