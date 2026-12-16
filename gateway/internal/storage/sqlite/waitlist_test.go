package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestWaitlistSignupDedupeAndDailyCap(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	id1, created, err := store.InsertWaitlistSignup(ctx, "unlimited-pilot", "a@x.io", "a@x.io", "", now, 2)
	if err != nil || !created || id1 <= 0 {
		t.Fatalf("first: id=%d created=%v err=%v", id1, created, err)
	}
	again, created, err := store.InsertWaitlistSignup(ctx, "unlimited-pilot", "a+2@x.io", "a@x.io", "", now, 2)
	if err != nil || created || again != id1 {
		t.Fatalf("repeat: id=%d created=%v err=%v", again, created, err)
	}
	if _, _, err := store.InsertWaitlistSignup(ctx, "unlimited-pilot", "b@x.io", "b@x.io", "", now, 2); err != nil {
		t.Fatal(err)
	}
	// Cap of 2 new rows per 24 hours reached: nothing stored.
	if _, _, err := store.InsertWaitlistSignup(ctx, "unlimited-pilot", "c@x.io", "c@x.io", "", now, 2); !errors.Is(err, storage.ErrQuotaExceeded) {
		t.Fatalf("over cap err=%v", err)
	}
	// A repeat is still answered while the cap is reached.
	if _, created, err := store.InsertWaitlistSignup(ctx, "unlimited-pilot", "b@x.io", "b@x.io", "", now, 2); err != nil || created {
		t.Fatalf("repeat over cap: created=%v err=%v", created, err)
	}
	// The window moves on.
	if _, created, err := store.InsertWaitlistSignup(ctx, "unlimited-pilot", "c@x.io", "c@x.io", "", now.Add(25*time.Hour), 2); err != nil || !created {
		t.Fatalf("next day: created=%v err=%v", created, err)
	}
	if err := store.UnsubscribeWaitlistSignup(ctx, id1, now); err != nil {
		t.Fatal(err)
	}
	if err := store.SetWaitlistEmailStatus(ctx, id1, storage.WaitlistEmailSent, "msg_1", now); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListWaitlistSignups(ctx, "unlimited-pilot", 10)
	if err != nil || len(rows) != 3 || rows[0].Email != "a@x.io" || rows[0].UnsubscribedAt.IsZero() ||
		rows[0].EmailStatus != storage.WaitlistEmailSent || rows[2].Email != "c@x.io" {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
}
