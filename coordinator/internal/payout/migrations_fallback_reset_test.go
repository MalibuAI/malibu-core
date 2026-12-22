package payout

import (
	"context"
	"database/sql"
	"io/fs"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/payout/migrations"
)

// The 0014 migration clears rotated_from only on rows that are still
// inside a cooling-off when it runs (SPEC-016 §3.3 fallback rule).
func TestMigration0014ClearsFallbackOnPendingRowsOnly(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	insert := func(providerID string, pendingUntil, rotatedFrom sql.NullString) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `
INSERT INTO provider_payout_addresses
  (provider_id, chain, address, payout_allowed, pending_until_utc, rotated_from, registered_at_utc, registered_against_hot_wallet)
VALUES (?, 'base-mainnet', '0xcurrent', 1, ?, ?, ?, '0xhot')`,
			providerID, pendingUntil, rotatedFrom, now.Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("insert %s: %v", providerID, err)
		}
	}
	str := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	insert("pending-with-fallback", str(now.Add(time.Hour).Format(time.RFC3339Nano)), str("0xold"))
	insert("pending-no-fallback", str(now.Add(time.Hour).Format(time.RFC3339Nano)), sql.NullString{})
	insert("matured-with-fallback", str(now.Add(-time.Hour).Format(time.RFC3339Nano)), str("0xold"))
	insert("never-pending", sql.NullString{}, str("0xold"))
	insert("pending-this-second", str(now.Add(300*time.Millisecond).Format(time.RFC3339Nano)), str("0xold"))
	insert("pending-with-offset", str(now.Add(time.Hour).In(time.FixedZone("x", 2*3600)).Format(time.RFC3339Nano)), str("0xold"))
	insert("pending-unparseable", str("not-a-time"), str("0xold"))

	body, err := fs.ReadFile(migrations.FS, "0014_pending_rotation_fallback_reset.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := db.ExecContext(ctx, string(body)); err != nil {
		t.Fatalf("exec migration: %v", err)
	}

	want := map[string]bool{ // provider -> rotated_from still set
		"pending-with-fallback": false,
		"pending-no-fallback":   false,
		"matured-with-fallback": true,
		"never-pending":         true,
		"pending-this-second":   false,
		"pending-with-offset":   false,
		"pending-unparseable":   false,
	}
	for providerID, wantSet := range want {
		var got sql.NullString
		if err := db.QueryRowContext(ctx,
			`SELECT rotated_from FROM provider_payout_addresses WHERE provider_id=?`, providerID,
		).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", providerID, err)
		}
		if got.Valid != wantSet {
			t.Errorf("%s: rotated_from set = %v, want %v", providerID, got.Valid, wantSet)
		}
	}
}
