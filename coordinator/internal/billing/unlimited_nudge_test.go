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

	// Eligible trials (inserted in order; pagination uses monotonic u.id ASC).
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
	// Excluded: has usage inside the current trial period (requests > 0).
	ok(t, uSub(s, "acct_used", "sub_used", "cus_10", "trial", "trialing", futureEnd, now.Add(-4*time.Hour)))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests) VALUES (?, ?, ?)`,
		"acct_used", now.Add(-4*time.Hour).UnixMilli(), 1); err != nil {
		t.Fatal(err)
	}
	// Included: historical usage from a prior period before this trial started.
	ok(t, uSub(s, "acct_prior_used", "sub_prior_used", "cus_10b", "trial", "trialing", futureEnd, now.Add(-4*time.Hour)))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests) VALUES (?, ?, ?)`,
		"acct_prior_used", now.Add(-72*time.Hour).UnixMilli(), 5); err != nil {
		t.Fatal(err)
	}
	// Included: usage row exists with requests == 0.
	ok(t, uSub(s, "acct_zero_row", "sub_zero_row", "cus_11", "trial", "trialing", futureEnd, now.Add(-5*time.Hour)))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests) VALUES (?, ?, ?)`,
		"acct_zero_row", now.Add(-5*time.Hour).UnixMilli(), 0); err != nil {
		t.Fatal(err)
	}

	got, err := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, 0, 100, now)
	ok(t, err)
	want := []string{"acct_old_ok", "acct_mid_ok", "acct_boundary", "acct_prior_used", "acct_zero_row"}
	if len(got) != len(want) {
		t.Fatalf("got %d trials (%+v), want %d (%v)", len(got), got, len(want), want)
	}
	for i, w := range want {
		if got[i].AccountID != w || got[i].ID <= 0 {
			t.Fatalf("trial[%d] = %+v, want %q with id>0", i, got[i], w)
		}
	}

	// Keyset pagination with limit=2 walks all 4 eligible rows with no gaps or duplicates.
	page1, err := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, 0, 2, now)
	ok(t, err)
	if len(page1) != 2 || page1[0].AccountID != "acct_old_ok" || page1[1].AccountID != "acct_mid_ok" {
		t.Fatalf("page1 = %+v", page1)
	}
	page2, err := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, page1[1].ID, 2, now)
	ok(t, err)
	if len(page2) != 2 || page2[0].AccountID != "acct_boundary" || page2[1].AccountID != "acct_prior_used" {
		t.Fatalf("page2 = %+v", page2)
	}
	page3, err := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, page2[1].ID, 2, now)
	ok(t, err)
	if len(page3) != 1 || page3[0].AccountID != "acct_zero_row" {
		t.Fatalf("page3 = %+v, want [acct_zero_row]", page3)
	}
	page4, err := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, page3[0].ID, 2, now)
	ok(t, err)
	if page4 == nil || len(page4) != 0 {
		t.Fatalf("page4 = %#v, want empty non-nil slice", page4)
	}

	// Empty slice (non-nil) when window matches nothing.
	empty, err := s.ListZeroUsageUnlimitedTrials(ctx, 12*time.Hour, 18*time.Hour, 0, 10, now)
	ok(t, err)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty = %#v, want non-nil empty slice", empty)
	}

	// High minAge (>24h, <=47h59m) is honored instead of silently clamped.
	ok(t, uSub(s, "acct_25h", "sub_25h", "cus_12", "trial", "trialing", futureEnd, now.Add(-25*time.Hour)))
	ok(t, uSub(s, "acct_27h", "sub_27h", "cus_13", "trial", "trialing", futureEnd, now.Add(-27*time.Hour)))
	high, err := s.ListZeroUsageUnlimitedTrials(ctx, 26*time.Hour, 30*time.Hour, 0, 10, now)
	ok(t, err)
	if len(high) != 1 || high[0].AccountID != "acct_27h" {
		t.Fatalf("high window = %+v, want only acct_27h", high)
	}

	// Invalid inputs rejected (never silently clamped).
	for name, fn := range map[string]func() error{
		"negative afterID": func() error {
			_, e := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 18*time.Hour, -1, 10, now)
			return e
		},
		"negative minAge": func() error {
			_, e := s.ListZeroUsageUnlimitedTrials(ctx, -time.Hour, 18*time.Hour, 0, 10, now)
			return e
		},
		"minAge too low": func() error {
			_, e := s.ListZeroUsageUnlimitedTrials(ctx, 4*time.Minute, 18*time.Hour, 0, 10, now)
			return e
		},
		"minAge too high": func() error {
			_, e := s.ListZeroUsageUnlimitedTrials(ctx, 48*time.Hour, 48*time.Hour, 0, 10, now)
			return e
		},
		"maxAge too high": func() error {
			_, e := s.ListZeroUsageUnlimitedTrials(ctx, 2*time.Hour, 49*time.Hour, 0, 10, now)
			return e
		},
		"equal window": func() error {
			_, e := s.ListZeroUsageUnlimitedTrials(ctx, 6*time.Hour, 6*time.Hour, 0, 10, now)
			return e
		},
		"inverted window": func() error {
			_, e := s.ListZeroUsageUnlimitedTrials(ctx, 8*time.Hour, 4*time.Hour, 0, 10, now)
			return e
		},
	} {
		if err := fn(); !errors.Is(err, ErrPlanInvalidInput) {
			t.Errorf("%s: got %v, want ErrPlanInvalidInput", name, err)
		}
	}
}
