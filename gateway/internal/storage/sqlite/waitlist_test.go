package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func openWaitlistStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func signup(email, canonical string, now time.Time, cap int) storage.WaitlistSignupRequest {
	return storage.WaitlistSignupRequest{Campaign: "unlimited-pilot", Email: email, Canonical: canonical, Now: now, GlobalPerDay: cap}
}

func TestWaitlistSignupDedupeAndDailyCap(t *testing.T) {
	ctx := context.Background()
	store := openWaitlistStore(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	id1, created, err := store.InsertWaitlistSignup(ctx, signup("a@x.io", "a@x.io", now, 2))
	if err != nil || !created || id1 <= 0 {
		t.Fatalf("first: id=%d created=%v err=%v", id1, created, err)
	}
	again, created, err := store.InsertWaitlistSignup(ctx, signup("a+2@x.io", "a@x.io", now, 2))
	if err != nil || created || again != id1 {
		t.Fatalf("repeat: id=%d created=%v err=%v", again, created, err)
	}
	if _, _, err := store.InsertWaitlistSignup(ctx, signup("b@x.io", "b@x.io", now, 2)); err != nil {
		t.Fatal(err)
	}
	// Cap reached: a new and a listed address get the same answer.
	for _, e := range []string{"c@x.io", "b@x.io"} {
		if _, _, err := store.InsertWaitlistSignup(ctx, signup(e, e, now, 2)); !errors.Is(err, storage.ErrQuotaExceeded) {
			t.Fatalf("%s over cap err=%v", e, err)
		}
	}
	// The window moves on.
	if _, created, err := store.InsertWaitlistSignup(ctx, signup("c@x.io", "c@x.io", now.Add(25*time.Hour), 2)); err != nil || !created {
		t.Fatalf("next day: created=%v err=%v", created, err)
	}
	rows, err := store.ListWaitlistSignups(ctx, "unlimited-pilot", 10)
	if err != nil || len(rows) != 3 || rows[0].Email != "a@x.io" || rows[2].Email != "c@x.io" || !rows[0].CreatedAt.Equal(now) {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
}

// Fixed-width times: sub-second rows sort correctly at the window edge.
func TestWaitlistWindowEdgeIsExact(t *testing.T) {
	ctx := context.Background()
	store := openWaitlistStore(t)
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if _, _, err := store.InsertWaitlistSignup(ctx, signup("a@x.io", "a@x.io", t0, 1)); err != nil {
		t.Fatal(err)
	}
	// 24h0.5s later the row is outside the window.
	if _, created, err := store.InsertWaitlistSignup(ctx, signup("b@x.io", "b@x.io", t0.Add(24*time.Hour+500*time.Millisecond), 2)); err != nil || !created {
		t.Fatalf("outside window: created=%v err=%v", created, err)
	}
	// b is at t0+24h0.5s; exactly 24h after it plus 0.4s, b is still inside.
	if _, _, err := store.InsertWaitlistSignup(ctx, signup("c@x.io", "c@x.io", t0.Add(48*time.Hour+400*time.Millisecond), 1)); !errors.Is(err, storage.ErrQuotaExceeded) {
		t.Fatalf("inside window err=%v", err)
	}
}

func TestWaitlistUnsubscribeIsFinal(t *testing.T) {
	ctx := context.Background()
	store := openWaitlistStore(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	id1, _, _ := store.InsertWaitlistSignup(ctx, signup("a@x.io", "a@x.io", now, 10))
	if err := store.UnsubscribeWaitlistSignup(ctx, id1, now); err != nil {
		t.Fatal(err)
	}
	id, created, err := store.InsertWaitlistSignup(ctx, signup("a@x.io", "a@x.io", now.Add(time.Minute), 10))
	if err != nil || created || id != id1 {
		t.Fatalf("resubmit id=%d created=%v err=%v", id, created, err)
	}
	rows, _ := store.ListWaitlistSignups(ctx, "unlimited-pilot", 10)
	if len(rows) != 1 || rows[0].UnsubscribedAt.IsZero() {
		t.Fatalf("rows=%+v", rows)
	}
}

func TestWaitlistClaimLifecycle(t *testing.T) {
	ctx := context.Background()
	store := openWaitlistStore(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	idA, _, _ := store.InsertWaitlistSignup(ctx, signup("a@x.io", "a@x.io", now, 10))
	idB, _, _ := store.InsertWaitlistSignup(ctx, signup("b@x.io", "b@x.io", now, 10))
	idC, _, _ := store.InsertWaitlistSignup(ctx, signup("c@x.io", "c@x.io", now, 10))
	store.UnsubscribeWaitlistSignup(ctx, idC, now)

	claim := func(at time.Time) []storage.WaitlistEmailJob {
		t.Helper()
		jobs, err := store.ClaimWaitlistEmails(ctx, storage.WaitlistClaim{
			Now: at, Limit: 10, StaleBefore: at.Add(-10 * time.Minute), RetryBefore: at.Add(-15 * time.Minute), MaxAttempts: 2,
			MaxPerDay: 100, DayStart: at.Add(-24 * time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	jobs := claim(now)
	if len(jobs) != 2 || jobs[0].ID != idA || jobs[1].ID != idB || jobs[0].Attempt != 1 {
		t.Fatalf("first claim=%+v (unsubscribed row must be skipped)", jobs)
	}
	if again := claim(now.Add(time.Minute)); len(again) != 0 {
		t.Fatalf("fresh claim reclaimed: %+v", again)
	}
	store.SetWaitlistEmailStatus(ctx, idA, storage.WaitlistEmailSent, "m1", now)
	store.SetWaitlistEmailStatus(ctx, idB, storage.WaitlistEmailFailed, "", now)
	if early := claim(now.Add(5 * time.Minute)); len(early) != 0 {
		t.Fatalf("failed row retried too soon: %+v", early)
	}
	retry := claim(now.Add(20 * time.Minute))
	if len(retry) != 1 || retry[0].ID != idB || retry[0].Attempt != 2 {
		t.Fatalf("retry=%+v", retry)
	}
	store.SetWaitlistEmailStatus(ctx, idB, storage.WaitlistEmailFailed, "", now.Add(20*time.Minute))
	if done := claim(now.Add(2 * time.Hour)); len(done) != 0 {
		t.Fatalf("row retried past MaxAttempts: %+v", done)
	}
}

func TestWaitlistClaimBudgetAndRelease(t *testing.T) {
	ctx := context.Background()
	store := openWaitlistStore(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for _, e := range []string{"a@x.io", "b@x.io", "c@x.io"} {
		store.InsertWaitlistSignup(ctx, signup(e, e, now, 10))
	}
	c := storage.WaitlistClaim{Now: now, Limit: 10, StaleBefore: now.Add(-time.Hour), RetryBefore: now.Add(-time.Hour),
		MaxAttempts: 3, MaxPerDay: 2, DayStart: now.Add(-time.Hour)}
	jobs, err := store.ClaimWaitlistEmails(ctx, c)
	if err != nil || len(jobs) != 2 || !jobs[0].CreatedAt.Equal(now) {
		t.Fatalf("budget 2 claimed %+v err=%v", jobs, err)
	}
	if more, _ := store.ClaimWaitlistEmails(ctx, c); len(more) != 0 {
		t.Fatalf("budget exceeded: %+v", more)
	}
	for _, j := range jobs {
		if err := store.ReleaseWaitlistEmail(ctx, j.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	// Released rows no longer count toward the budget and keep attempt 0.
	again, _ := store.ClaimWaitlistEmails(ctx, c)
	if len(again) != 2 || again[0].Attempt != 1 {
		t.Fatalf("after release: %+v", again)
	}
}
