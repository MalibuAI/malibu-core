package billing

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

// openRoutedHoldsPlanDB opens a fresh billing schema with no sqlite_stat1, as
// production runs, so query plans are chosen from the schema alone.
func openRoutedHoldsPlanDB(t *testing.T) *sql.DB {
	t.Helper()
	store, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.DB()
	if _, err := NewStore(db); err != nil {
		t.Fatal(err)
	}
	var stats int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_stat1'`).Scan(&stats); err != nil {
		t.Fatal(err)
	}
	if stats != 0 {
		t.Fatal("fixture must not carry sqlite_stat1; production plans run without it")
	}
	return db
}

func routedHoldsQueryPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "\n")
}

func TestBillingMigrationCreatesRoutedHoldsActiveCreatedIndex(t *testing.T) {
	db := openRoutedHoldsPlanDB(t)
	if !indexExists(t, db, "routed_holds", "idx_routed_holds_active_created") {
		t.Fatal("missing idx_routed_holds_active_created after migration")
	}
}

// The stale-hold reaper and its gauge must seek active holds past the cutoff
// through idx_routed_holds_active_created. Without it the planner scans every
// routed hold ever recorded (closed holds are never deleted) and the reaper
// also sorts the result in a temp b-tree.
func TestStaleRoutedHoldQueriesUseActiveCreatedIndex(t *testing.T) {
	db := openRoutedHoldsPlanDB(t)
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)

	plan := routedHoldsQueryPlan(t, db, listStaleRoutedHoldsSQL, cutoff, 100)
	if !strings.Contains(plan, "SEARCH routed_holds USING INDEX idx_routed_holds_active_created (created_at<?)") {
		t.Fatalf("stale hold list does not seek idx_routed_holds_active_created:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN routed_holds") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("stale hold list scans or sorts routed_holds:\n%s", plan)
	}

	plan = routedHoldsQueryPlan(t, db, countStaleRoutedHoldsSQL, cutoff)
	if !strings.Contains(plan, "SEARCH routed_holds USING COVERING INDEX idx_routed_holds_active_created (created_at<?)") {
		t.Fatalf("stale hold count is not answered from idx_routed_holds_active_created:\n%s", plan)
	}

	plan = routedHoldsQueryPlan(t, db, listStaleUnlimitedRoutedHoldsSQL, cutoff, 100)
	if !strings.Contains(plan, "SEARCH routed_holds USING INDEX idx_routed_holds_active_created (created_at<?)") {
		t.Fatalf("stale unlimited hold list does not seek idx_routed_holds_active_created:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN routed_holds") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("stale unlimited hold list scans or sorts routed_holds:\n%s", plan)
	}
}

func TestReapStaleUnlimitedRoutedHoldsIsolation(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	day := now.Format("2006-01-02")

	// 1. Prepaid hold older than 25m must NOT be reaped by the Unlimited reaper.
	seedPrepaidAccount(t, store, "acct-prepaid-reap", 10_000)
	prepaidHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-prepaid-reap",
		RequestID:           "req-prepaid-old",
		Model:               slowLaneModel,
		NormalizedModel:     slowLaneModel,
		Funding:             RoutedFundingPrepaid,
		Day:                 day,
		MaxPromptTokens:     1000,
		MaxOutputTokens:     500,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now.Add(-40 * time.Minute),
	})
	if err != nil {
		t.Fatalf("admit prepaid hold: %v", err)
	}

	// 1b. Allowance (non-Unlimited) hold older than 25m must NOT be reaped.
	seedAllowanceGrant(t, store, "acct-allow-reap", day, 10_000)
	allowHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-allow-reap",
		RequestID:           "req-allow-old",
		Model:               slowLaneModel,
		NormalizedModel:     slowLaneModel,
		Funding:             RoutedFundingAllowance,
		Day:                 day,
		MaxPromptTokens:     1000,
		MaxOutputTokens:     500,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now.Add(-40 * time.Minute),
	})
	if err != nil {
		t.Fatalf("admit allowance hold: %v", err)
	}

	// 2. Non-offline Unlimited hold older than 25m MUST be reaped.
	cfg := bucketTestConfig(store, 400_000)
	cfg.FairUseUnitsPerDay = 10_000_000
	store.SetUnlimitedPlanConfig(cfg)
	subscribeAgentsForTest(t, store, "acct-unl-reap", 1, now.Add(-2*time.Hour))
	unlOld := mustAdmitBucket(t, store, "acct-unl-reap", "req-unl-old", now.Add(-30*time.Minute))

	// 3. Offline Unlimited hold older than 25m must NOT be reaped by the Unlimited reaper.
	unlOffline := mustAdmitBucket(t, store, "acct-unl-reap", "req-unl-offline", now.Add(-40*time.Minute))
	if _, err := store.db.ExecContext(ctx, `UPDATE routed_holds SET offline = 1 WHERE hold_id = ?`, unlOffline.HoldID); err != nil {
		t.Fatalf("mark offline hold: %v", err)
	}

	// 4. Fresh non-offline Unlimited hold (10m old) must NOT be reaped.
	unlFresh := mustAdmitBucket(t, store, "acct-unl-reap", "req-unl-fresh", now.Add(-10*time.Minute))

	reaped, err := store.ReapStaleUnlimitedRoutedHolds(ctx, 25*time.Minute, 100, now)
	if err != nil || reaped != 1 {
		t.Fatalf("ReapStaleUnlimitedRoutedHolds got reaped=%d err=%v, want 1", reaped, err)
	}

	assertStatus := func(holdID, want string) {
		t.Helper()
		var got string
		if err := store.db.QueryRowContext(ctx, `SELECT status FROM routed_holds WHERE hold_id = ?`, holdID).Scan(&got); err != nil {
			t.Fatalf("status lookup %s: %v", holdID, err)
		}
		if got != want {
			t.Fatalf("hold %s status = %q, want %q", holdID, got, want)
		}
	}
	assertStatus(unlOld.HoldID, "closed")
	assertStatus(unlFresh.HoldID, "active")
	assertStatus(unlOffline.HoldID, "active")
	assertStatus(prepaidHold.HoldID, "active")
	assertStatus(allowHold.HoldID, "active")

	// Late close on the already-reaped Unlimited hold is idempotent with 0 gross_credits.
	lateCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           unlOld.HoldID,
		PromptTokens:     100,
		CompletionTokens: 50,
		SettleReason:     "completed",
		Now:              now.Add(time.Minute),
	})
	if err != nil || lateCharge.GrossCredits != 0 {
		t.Fatalf("late close on reaped unlimited hold: err=%v charge=%+v", err, lateCharge)
	}

	// At now+3h all 4 remaining active holds (prepaid, allowance, offline, and
	// fresh, which is now 3h10m old) are past the 3h cutoff and are reaped.
	reapedAll, err := store.ReapStaleRoutedHolds(ctx, 3*time.Hour, 100, now.Add(3*time.Hour))
	if err != nil || reapedAll != 4 {
		t.Fatalf("ReapStaleRoutedHolds at 3h got reaped=%d err=%v, want 4", reapedAll, err)
	}
}
