package billing

import (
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

func TestBillingMigrationCreatesRoutedHoldsStatusCreatedIndex(t *testing.T) {
	db := openRoutedHoldsPlanDB(t)
	if !indexExists(t, db, "routed_holds", "idx_routed_holds_status_created") {
		t.Fatal("missing idx_routed_holds_status_created after migration")
	}
}

// The stale-hold reaper and its gauge must seek active holds past the cutoff
// through idx_routed_holds_status_created. Without it the planner scans every
// routed hold ever recorded (closed holds are never deleted) and the reaper
// also sorts the result in a temp b-tree.
func TestStaleRoutedHoldQueriesUseStatusCreatedIndex(t *testing.T) {
	db := openRoutedHoldsPlanDB(t)
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)

	plan := routedHoldsQueryPlan(t, db, listStaleRoutedHoldsSQL, cutoff, 100)
	if !strings.Contains(plan, "SEARCH routed_holds USING INDEX idx_routed_holds_status_created (status=? AND created_at<?)") {
		t.Fatalf("stale hold list does not seek idx_routed_holds_status_created:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN routed_holds") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("stale hold list scans or sorts routed_holds:\n%s", plan)
	}

	plan = routedHoldsQueryPlan(t, db, countStaleRoutedHoldsSQL, cutoff)
	if !strings.Contains(plan, "SEARCH routed_holds USING COVERING INDEX idx_routed_holds_status_created (status=? AND created_at<?)") {
		t.Fatalf("stale hold count is not answered from idx_routed_holds_status_created:\n%s", plan)
	}
}
