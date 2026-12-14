package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

const importTestTS = "2026-12-01T00:00:00Z"

func newImportTestDB(t *testing.T, mutate func(db *sql.DB)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "g.db")
	store, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(store.db)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// Immutable inspection needs a self-contained file.
	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := SnapshotInto(context.Background(), path, snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func execT(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func TestInspectImportSnapshotCounts(t *testing.T) {
	path := newImportTestDB(t, func(db *sql.DB) {
		execT(t, db, `PRAGMA foreign_keys = OFF`)
		q := `INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, settlement_hold, expires_at, created_at) VALUES('a', ?, 'd', 1, ?, ?, ?, ?)`
		execT(t, db, q, "q-active", "active", 0, importTestTS, importTestTS)
		execT(t, db, q, "q-hold", "active", 1, importTestTS, importTestTS)
		execT(t, db, q, "q-stale", "stale_held", 1, importTestTS, importTestTS)
		execT(t, db, q, "q-settled", "settled", 0, importTestTS, importTestTS)
		execT(t, db, `INSERT INTO concurrency_reservations(account_id, request_id, status, expires_at, created_at) VALUES('a','c','active',?,?)`, importTestTS, importTestTS)
		execT(t, db, `INSERT INTO settlement_fallback_candidates(account_id, request_id, required_internal_request_id, reservation_created_at,
			window_date, prompt_tokens, completion_tokens, max_total_tokens, token_source, outcome)
			VALUES('a','q-hold','i',?,'d',1,1,10,'provider_reported','ok')`, importTestTS)
		for i, st := range []string{"active", "held", "quarantined", "settled", "refunded", "stale_held"} {
			execT(t, db, `INSERT INTO wallet_session_reservations(session_id, request_id, account_id, reserved_tokens, status, expires_at, created_at)
				VALUES('s', ?, 'a', 1, ?, ?, ?)`, "w"+string(rune('0'+i)), st, importTestTS, importTestTS)
		}
		for i, st := range []string{"claimed", "dispatch_armed", "dispatched", "metadata_only", "finalized", "refunded", "held", "quarantined", "stale_held"} {
			execT(t, db, `INSERT INTO wallet_session_replays(session_id, request_id, method, canonical_route, semantic_headers_hash, raw_body_hash, state, created_at, updated_at)
				VALUES('s', ?, 'POST', '/r', x'00', x'00', ?, ?, ?)`, "r"+string(rune('0'+i)), st, importTestTS, importTestTS)
		}
	})
	r, err := InspectImportSnapshot(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	want := ImportSnapshotReport{
		SchemaVersion: r.SchemaVersion, ActiveQuotaReservations: 2, ActiveConcurrencyReservations: 1,
		ActiveSettlementHolds: 1, UnresolvedFallbackCandidates: 1,
		OpenWalletSessionReservations: 3, PendingWalletSessionReplays: 3, StaleHeld: 1,
	}
	if r != want || !r.InFlight() || r.SchemaVersion != maxKnownSchemaVersion {
		t.Fatalf("report = %+v, want %+v", r, want)
	}
	for _, side := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(path + side); err == nil {
			t.Fatalf("immutable inspection created %s", side)
		}
	}
}

func TestInspectImportSnapshotRejects(t *testing.T) {
	ctx := context.Background()
	clean := newImportTestDB(t, nil)
	if r, err := InspectImportSnapshot(ctx, clean); err != nil || r.InFlight() {
		t.Fatalf("clean database: %+v %v", r, err)
	}
	tooNew := newImportTestDB(t, func(db *sql.DB) {
		execT(t, db, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, maxKnownSchemaVersion+1, importTestTS)
	})
	if _, err := InspectImportSnapshot(ctx, tooNew); err == nil || !strings.Contains(err.Error(), "max-known") {
		t.Fatalf("too-new schema: %v", err)
	}
	notGateway := filepath.Join(t.TempDir(), "other.db")
	db, _ := sql.Open("sqlite", notGateway)
	execT(t, db, `CREATE TABLE t(x)`)
	db.Close()
	if _, err := InspectImportSnapshot(ctx, notGateway); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("non-gateway database: %v", err)
	}
	raw, _ := os.ReadFile(clean)
	for i := len(raw) / 2; i < len(raw)/2+4096 && i < len(raw); i++ {
		raw[i] = 0xff
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt.db")
	os.WriteFile(corrupt, raw, 0o600)
	if _, err := InspectImportSnapshot(ctx, corrupt); err == nil {
		t.Fatal("corrupt database accepted")
	} else if !errors.Is(err, ErrImportIntegrity) && !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("corrupt database: %v", err)
	}
}

func TestLockdownImportedDB(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "g.db")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetKillSwitch(ctx, storage.KillSwitchState{UpdatedAt: time.Now().Add(-time.Hour)})
	_ = store.SetCapacityTier(ctx, storage.CapacityTier{Tier: 3, UpdatedAt: time.Now().Add(-time.Hour)})
	store.Close()

	if _, err := LockDownImportedDB(ctx, path, time.Now(), ImportRecord{}); err == nil {
		t.Fatal("empty import record accepted")
	}
	rec := ImportRecord{SHA256: strings.Repeat("cd", 32), SchemaVersion: 19, PlaintextBytes: 4096, ImportedAt: "2026-12-11T00:00:00Z"}
	written, err := LockDownImportedDB(ctx, path, time.Now(), rec)
	if err != nil {
		t.Fatal(err)
	}
	rec.OriginalCapacityTier, rec.CapacityTier = 3, 2
	if written != rec {
		t.Fatalf("written record = %+v, want %+v", written, rec)
	}
	for _, side := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(path + side); err == nil {
			t.Fatalf("lockdown left %s", side)
		}
	}
	got, found, err := ReadImportRecord(ctx, path)
	if err != nil || !found || got != rec {
		t.Fatalf("record = %+v found=%v err=%v", got, found, err)
	}
	store, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ks, err := store.GetKillSwitch(ctx)
	if err != nil || !ks.AllPublicAPI || !ks.DemoOnly || !ks.InstantSignupOff || !ks.SellerMarketplaceOff || ks.UpdatedAt.IsZero() {
		t.Fatalf("kill switch = %+v err=%v", ks, err)
	}

	// A database that was never imported has no record.
	plain := filepath.Join(t.TempDir(), "p.db")
	s2, _ := Open(ctx, plain)
	s2.Close()
	if _, found, err := ReadImportRecord(ctx, plain); err != nil || found {
		t.Fatalf("plain database: found=%v err=%v", found, err)
	}
}

// Production's capacity policy survives the import, capped at 2: tier >= 1
// still closes signup and tier >= 2 still halves quotas, while a tier-3
// de-escalation (the automatic all_public_api lift) cannot happen.
func TestLockdownCapacityTierKeepsPolicyCappedAt2(t *testing.T) {
	ctx := context.Background()
	for _, prod := range []int{0, 1, 2, 3} {
		path := filepath.Join(t.TempDir(), "g.db")
		store, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if prod > 0 {
			if err := store.SetCapacityTier(ctx, storage.CapacityTier{Tier: prod, Signals: "monthly_cost", UpdatedAt: time.Now().Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		store.Close()
		rec, err := LockDownImportedDB(ctx, path, time.Now(), ImportRecord{SHA256: strings.Repeat("ef", 32)})
		if err != nil {
			t.Fatalf("prod tier %d: %v", prod, err)
		}
		want := prod
		if want > 2 {
			want = 2
		}
		if rec.OriginalCapacityTier != prod || rec.CapacityTier != want {
			t.Fatalf("prod tier %d: record = %+v", prod, rec)
		}
		store, err = Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		tier, err := store.GetCapacityTier(ctx)
		store.Close()
		if err != nil || tier.Tier != want {
			t.Fatalf("prod tier %d: installed tier %+v err=%v", prod, tier, err)
		}
	}
}

// TestHasImportRecord: present after LockDownImportedDB, absent on a plain
// database and on one without runtime_config (false, nil), and an error on
// a closed database.
func TestHasImportRecord(t *testing.T) {
	ctx := context.Background()
	open := func(t *testing.T, path string) *Store {
		t.Helper()
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}

	plain := open(t, filepath.Join(t.TempDir(), "g.db"))
	if has, err := plain.HasImportRecord(ctx); err != nil || has {
		t.Fatalf("plain database: %v, %v", has, err)
	}

	importedPath := newImportTestDB(t, nil)
	if _, err := LockDownImportedDB(ctx, importedPath, time.Now(), ImportRecord{SHA256: strings.Repeat("ab", 32)}); err != nil {
		t.Fatal(err)
	}
	if has, err := open(t, importedPath).HasImportRecord(ctx); err != nil || !has {
		t.Fatalf("imported database: %v, %v", has, err)
	}

	dropped := open(t, filepath.Join(t.TempDir(), "g.db"))
	if _, err := dropped.db.ExecContext(ctx, `DROP TABLE runtime_config`); err != nil {
		t.Fatal(err)
	}
	if has, err := dropped.HasImportRecord(ctx); err != nil || has {
		t.Fatalf("no runtime_config table: %v, %v", has, err)
	}

	closed, err := Open(ctx, filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := closed.HasImportRecord(ctx); err == nil {
		t.Fatal("closed database: no error")
	}
}
