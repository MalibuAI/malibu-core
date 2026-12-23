package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func pairStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func reserveAs(t *testing.T, s *Store, ctx context.Context, id string, at time.Time) {
	t.Helper()
	if _, err := s.AcquireConcurrency(ctx, storage.ConcurrencyRequest{AccountID: "acct", RequestID: id, Limit: 100, CreatedAt: at, ExpiresAt: at.Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReserveQuota(ctx, storage.ReservationRequest{AccountID: "acct", RequestID: id, WindowDate: at.Format("2006-01-02"), RequestedTokens: 10, DailyQuota: 1 << 30, CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
}

func activeRequests(t *testing.T, s *Store, table string) map[string]bool {
	t.Helper()
	rows, err := s.db.Query("SELECT request_id FROM " + table + " WHERE status = 'active'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out[id] = true
	}
	return out
}

func TestPairOwnerReservations(t *testing.T) {
	ctx := context.Background()
	s := pairStore(t)
	mine, err := NewPairOwner()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := NewPairOwner()
	if mine == other || !ValidPairOwner(mine) || s.SetPairOwner("blue") == nil {
		t.Fatal("owner names")
	}
	if err := s.CreateAccount(ctx, storage.Account{AccountID: "acct", Status: "active", QuotaClass: "default", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-time.Hour)
	reserveAs(t, s, ctx, "unowned", old)
	if err := s.SetPairOwner(mine); err != nil {
		t.Fatal(err)
	}
	reserveAs(t, s, ctx, "mine", old)
	reserveAs(t, s, storage.WithReservationOwner(ctx, other), "other", old)

	if _, _, err := s.ReleaseOrphanedReservations(ctx, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"quota_reservations", "concurrency_reservations"} {
		if got := activeRequests(t, s, table); len(got) != 1 || !got["other"] {
			t.Fatalf("%s after a start: %v", table, got)
		}
	}
	if _, _, err := s.ReleasePairOwner(ctx, mine, time.Now()); err == nil {
		t.Fatal("released its own rows")
	}
	q, c, err := s.ReleasePairOwner(ctx, other, time.Now())
	if err != nil || q != 1 || c != 1 {
		t.Fatalf("release: %d %d %v", q, c, err)
	}
	third, _ := NewPairOwner()
	reserveAs(t, s, ctx, "mine2", old)
	reserveAs(t, s, storage.WithReservationOwner(ctx, other), "other2", old)
	reserveAs(t, s, storage.WithReservationOwner(ctx, third), "third", old)
	if q, c, err := s.ReleaseOtherPairOwners(ctx, time.Now()); err != nil || q != 2 || c != 2 {
		t.Fatalf("release of all others: %d %d %v", q, c, err)
	}
	if got := activeRequests(t, s, "quota_reservations"); len(got) != 1 || !got["mine2"] {
		t.Fatalf("left: %v", got)
	}
}

func TestFreezeWrites(t *testing.T) {
	ctx := context.Background()
	s := pairStore(t)
	add := func(id string) error {
		return s.CreateAccount(ctx, storage.Account{AccountID: id, Status: "active", QuotaClass: "default", CreatedAt: time.Now()})
	}
	if err := s.FreezeWrites(ctx, true); err != nil {
		t.Fatal(err)
	}
	// A refused BEGIN IMMEDIATE drops the connection; its replacements refuse too.
	for i := 0; i < 3; i++ {
		if add("a") == nil {
			t.Fatal("a frozen database took a write")
		}
		if err := s.ReleaseConcurrency(ctx, "a", "b", time.Now()); err == nil {
			t.Fatal("a frozen database took a write")
		}
		if _, err := s.AcquireConcurrency(ctx, storage.ConcurrencyRequest{AccountID: "a", RequestID: "r", Limit: 1, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err == nil {
			t.Fatal("a frozen database took a transaction")
		}
	}
	if _, err := s.LookupAccount(ctx, "a"); err != storage.ErrNotFound {
		t.Fatalf("read while frozen: %v", err)
	}
	if err := s.FreezeWrites(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := add("a"); err != nil {
		t.Fatal(err)
	}
}
