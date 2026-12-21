package billing

import (
	"errors"
	"testing"
	"time"
)

func TestListZeroUsageUnlimitedTrials(t *testing.T) {
	s, ctx, now := uSetup(t)
	futureEnd := now.Add(20 * time.Hour).UnixMilli()
	pastEnd := now.Add(-1 * time.Minute).UnixMilli()

	// Eligible trials (oldest first).
	ok(t, uSub(s, "acct_old_ok", "sub_old_ok", "cus_1", "trial", "trialing", futureEnd, now.Add(-10*time.Hour)))
	ok(t, uSub(s, "acct_mid_ok", "sub_mid_ok", "cus_2", "trial", "trialing", futureEnd, now.Add(-3*time.Hour)))
	// Exact boundary at 2h should be included.
	ok(t, uSub(s, "acct_boundary", "sub_boundary", "cus_3", "trial", "trialing", futureEnd, now.Add(-2*time.Hour)))

	// Excluded: too new (<2h).
	ok(t, uSub(s, "acct_too_new", "sub_too_new", "cus_4", "trial", "trialing", futureEnd, now.Add(-90*time.Minute)))
	// Excluded: too old (>18h).
	ok(t, uSub(s, "acct_too_old", "sub_too_old", "cus_5", "trial", "trialing", futureEnd, now.Add(-19*time.Hour)))
	// Excluded: trial already ended.
	ok(t, uSub(s, "acct_expired", "sub_expired", "cus_6", "trial", "trialing", pastEnd, now.Add(-5*time.Hour)))
	// Excluded: cancel_at_period_end = 1.
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_cancel_end", StripeSubscriptionID: "sub_cancel_end", StripeCustomerID: "cus_7",
		Mode: "trial", Agents: 1, Status: "trialing", TrialEndMs: futureEnd, CancelAtPeriodEnd: true,
	}, now.Add(-4*time.Hour)))
	// Excluded: non-trialing status.
	ok(t, uSub(s, "acct_past_due", "sub_past_due", "cus_8", "trial", "past_due", futureEnd, now.Add(-4*time.Hour)))
	// Excluded: monthly mode.
	ok(t, uSub(s, "acct_monthly", "sub_monthly", "cus_9", "monthly", "active", futureEnd, now.Add(-4*time.Hour)))
	// Excluded: has usage (requests > 0).
	ok(t, uSub(s, "acct_used", "sub_used", "cus_10", "trial", "trialing", futureEnd, now.Add(-4*time.Hour)))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests) VALUES (?, ?, ?)`,
		"acct_used", now.Add(-4*time.Hour).UnixMilli(), 1); err != nil {
		t.Fatal(err)
	}
	// Included: usage row exists with requests == 0.
	ok(t, uSub(s, "acct_zero_row", "sub_zero_row", "cus_11", "trial", "trialing", futureEnd, now.Add(-5*time.Hour)))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests) VALUES (?, ?, ?)`,
		"acct_zero_row", now.Add(-5*time.Hour).UnixMilli(), 0); err != nil {
		t.Fatal(err)
	}

	got, err := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, 100, now)
	ok(t, err)
	want := []string{"acct_old_ok", "acct_zero_row", "acct_mid_ok", "acct_boundary"}
	if len(got) != len(want) {
		t.Fatalf("got %d trials (%+v), want %d (%v)", len(got), got, len(want), want)
	}
	for i, w := range want {
		if got[i].AccountID != w {
			t.Fatalf("trial[%d] = %q, want %q", i, got[i].AccountID, w)
		}
	}

	// Limit enforcement.
	limited, err := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, 2, now)
	ok(t, err)
	if len(limited) != 2 || limited[0].AccountID != "acct_old_ok" || limited[1].AccountID != "acct_zero_row" {
		t.Fatalf("limited = %+v, want first 2", limited)
	}

	// Empty slice (non-nil) when window matches nothing.
	empty, err := s.ListZeroUsageUnlimitedTrials(ctx, 12*time.Hour, 18*time.Hour, 10, now)
	ok(t, err)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty = %#v, want non-nil empty slice", empty)
	}

	// Invalid window rejected.
	if _, err := s.ListZeroUsageUnlimitedTrials(ctx, 6*time.Hour, 6*time.Hour, 10, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("equal window err = %v, want ErrPlanInvalidInput", err)
	}
	if _, err := s.ListZeroUsageUnlimitedTrials(ctx, 8*time.Hour, 4*time.Hour, 10, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("inverted window err = %v, want ErrPlanInvalidInput", err)
	}
}
