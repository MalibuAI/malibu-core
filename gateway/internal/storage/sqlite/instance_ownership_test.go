package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Blue/green: two gateway processes share one gateway.db. Each must only ever
// release its own instance's rows at boot, and a peer's rows only once the
// peer is proven dead (ReleaseInstanceReservations).

func openInstanceStore(t *testing.T, path, instance string) *Store {
	t.Helper()
	store, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open %s: %v", instance, err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.SetOwnerInstance(instance); err != nil {
		t.Fatalf("SetOwnerInstance(%q): %v", instance, err)
	}
	return store
}

func ownerOf(t *testing.T, store *Store, requestID string) (quota, concurrency string) {
	t.Helper()
	if err := store.db.QueryRow(`SELECT owner_instance FROM quota_reservations WHERE request_id = ?`, requestID).Scan(&quota); err != nil {
		t.Fatalf("quota owner %s: %v", requestID, err)
	}
	if err := store.db.QueryRow(`SELECT owner_instance FROM concurrency_reservations WHERE request_id = ?`, requestID).Scan(&concurrency); err != nil {
		t.Fatalf("concurrency owner %s: %v", requestID, err)
	}
	return quota, concurrency
}

func TestReservationsAreStampedWithOwnerInstance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	blue := openInstanceStore(t, path, "blue")
	legacy := openInstanceStore(t, path, "")
	createAccount(t, blue, "acct_owner")
	at := fixedTime()
	reserveOrphanFixture(t, blue, "acct_owner", "req_blue", 10, at)
	reserveOrphanFixture(t, legacy, "acct_owner", "req_legacy", 10, at)
	if q, c := ownerOf(t, blue, "req_blue"); q != "blue" || c != "blue" {
		t.Fatalf("blue row owners quota=%q concurrency=%q, want blue/blue", q, c)
	}
	if q, c := ownerOf(t, blue, "req_legacy"); q != "" || c != "" {
		t.Fatalf("legacy row owners quota=%q concurrency=%q, want empty", q, c)
	}
}

func TestBootReleaseNeverTouchesPeerInstanceRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	blue := openInstanceStore(t, path, "blue")
	createAccount(t, blue, "acct_bg")
	bootedAt := fixedTime()
	// Blue is still streaming this one when green boots.
	reserveOrphanFixture(t, blue, "acct_bg", "req_blue_live", 300, bootedAt.Add(-time.Minute))
	// A legacy (pre-blue/green) process left this one.
	legacy := openInstanceStore(t, path, "")
	reserveOrphanFixture(t, legacy, "acct_bg", "req_legacy_live", 200, bootedAt.Add(-time.Minute))
	// A previous green process left this one: green's own orphan.
	oldGreen := openInstanceStore(t, path, "green")
	reserveOrphanFixture(t, oldGreen, "acct_bg", "req_green_orphan", 100, bootedAt.Add(-2*time.Minute))

	green := openInstanceStore(t, path, "green")
	quota, concurrency, err := green.ReleaseOrphanedReservations(ctx, bootedAt, bootedAt)
	if err != nil {
		t.Fatalf("ReleaseOrphanedReservations: %v", err)
	}
	if quota != 1 || concurrency != 1 {
		t.Fatalf("released quota=%d concurrency=%d, want only green's own orphan (1/1)", quota, concurrency)
	}
	if q, _, c := reservationStatuses(t, green, "acct_bg", "req_green_orphan"); q != "expired" || c != "expired" {
		t.Fatalf("green orphan quota=%s concurrency=%s, want expired", q, c)
	}
	for _, id := range []string{"req_blue_live", "req_legacy_live"} {
		if q, _, c := reservationStatuses(t, green, "acct_bg", id); q != "active" || c != "active" {
			t.Fatalf("%s quota=%s concurrency=%s, want untouched active (peer may be serving it)", id, q, c)
		}
	}

	// A legacy-mode process keeps the pre-blue/green behavior for legacy rows.
	quota, concurrency, err = legacy.ReleaseOrphanedReservations(ctx, bootedAt, bootedAt)
	if err != nil || quota != 1 || concurrency != 1 {
		t.Fatalf("legacy boot release quota=%d concurrency=%d err=%v, want 1/1/nil", quota, concurrency, err)
	}
	if q, _, _ := reservationStatuses(t, green, "acct_bg", "req_blue_live"); q != "active" {
		t.Fatalf("legacy boot release touched blue row: %s", q)
	}
}

func TestReleaseInstanceReservationsReleasesDeadPeerRowsOfAnyAge(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	blue := openInstanceStore(t, path, "blue")
	green := openInstanceStore(t, path, "green")
	createAccount(t, blue, "acct_peer")
	at := fixedTime()
	// Admitted by blue AFTER green booted (before the nginx swap): a
	// boot-time cutoff would miss it; ownership does not.
	reserveOrphanFixture(t, blue, "acct_peer", "req_blue_late", 50, at.Add(time.Minute))
	reserveOrphanFixture(t, blue, "acct_peer", "req_blue_held", 40, at)
	if err := blue.MarkReservationSettlementHold(ctx, "acct_peer", "req_blue_held"); err != nil {
		t.Fatalf("MarkReservationSettlementHold: %v", err)
	}
	reserveOrphanFixture(t, green, "acct_peer", "req_green_live", 30, at.Add(time.Minute))

	releasedAt := at.Add(2 * time.Minute)
	quota, concurrency, err := green.ReleaseInstanceReservations(ctx, "blue", releasedAt)
	if err != nil {
		t.Fatalf("ReleaseInstanceReservations: %v", err)
	}
	if quota != 1 || concurrency != 2 {
		t.Fatalf("released quota=%d concurrency=%d, want 1 (held row kept) and 2", quota, concurrency)
	}
	if q, _, c := reservationStatuses(t, green, "acct_peer", "req_blue_late"); q != "expired" || c != "expired" {
		t.Fatalf("blue late row quota=%s concurrency=%s, want expired", q, c)
	}
	if q, hold, _ := reservationStatuses(t, green, "acct_peer", "req_blue_held"); q != "active" || hold != 1 {
		t.Fatalf("blue held row quota=%s hold=%d, want active/1 for the SPEC-022 reconciler", q, hold)
	}
	if q, _, c := reservationStatuses(t, green, "acct_peer", "req_green_live"); q != "active" || c != "active" {
		t.Fatalf("green's own live row quota=%s concurrency=%s, want active", q, c)
	}
	if quota, concurrency, err := green.ReleaseInstanceReservations(ctx, "blue", releasedAt); err != nil || quota != 0 || concurrency != 0 {
		t.Fatalf("second release quota=%d concurrency=%d err=%v, want 0/0/nil", quota, concurrency, err)
	}
}

func TestReleaseInstanceReservationsRefusesOwnInstanceAndBadNames(t *testing.T) {
	green := openInstanceStore(t, filepath.Join(t.TempDir(), "gateway.db"), "green")
	if _, _, err := green.ReleaseInstanceReservations(context.Background(), "green", fixedTime()); err == nil {
		t.Fatal("releasing this process's own instance must be refused")
	}
	for _, bad := range []string{"Blue", "red", "../x", "a b", "x;drop"} {
		if err := ValidateInstanceName(bad); err == nil {
			t.Fatalf("ValidateInstanceName(%q) accepted", bad)
		}
		if _, _, err := green.ReleaseInstanceReservations(context.Background(), bad, fixedTime()); err == nil {
			t.Fatalf("ReleaseInstanceReservations(%q) accepted", bad)
		}
	}
	if err := green.SetOwnerInstance("Bad"); err == nil {
		t.Fatal("SetOwnerInstance accepted an invalid name")
	}
}

func TestOwnerInstanceMigrationIsIdempotentAndKeepsSchemaVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	first := openInstanceStore(t, path, "")
	var before int
	if err := first.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&before); err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if err := first.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var after int
	if err := first.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&after); err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if after != before || after > maxKnownSchemaVersion {
		t.Fatalf("schema version before=%d after=%d max=%d: owner_instance must not bump it", before, after, maxKnownSchemaVersion)
	}
}

func TestDeadPeerProbeUsesOwnerIndexes(t *testing.T) {
	store := openInstanceStore(t, filepath.Join(t.TempDir(), "gateway.db"), "green")
	for table, index := range map[string]string{
		"quota_reservations":       "idx_quota_active_owner",
		"concurrency_reservations": "idx_concurrency_active_owner",
	} {
		rows, err := store.db.Query(`EXPLAIN QUERY PLAN SELECT 1 FROM `+table+` WHERE status = 'active' AND owner_instance = ?`, "blue")
		if err != nil {
			t.Fatalf("explain %s: %v", table, err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatal(err)
			}
			plan += detail + "; "
		}
		rows.Close()
		if !strings.Contains(plan, index) {
			t.Fatalf("%s probe plan %q does not use %s (a full scan under the sweep)", table, plan, index)
		}
	}
	// Nothing pending: no write transaction, nothing released.
	if quota, concurrency, err := store.ReleaseInstanceReservations(context.Background(), "blue", fixedTime()); err != nil || quota != 0 || concurrency != 0 {
		t.Fatalf("empty release quota=%d concurrency=%d err=%v", quota, concurrency, err)
	}
}
