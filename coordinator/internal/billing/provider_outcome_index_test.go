package billing

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func openBillingSchemaForPlanTest(t *testing.T) *sql.DB {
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

func explainBillingPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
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

func TestBillingMigrationCreatesProviderOutcomeIndex(t *testing.T) {
	db := openBillingSchemaForPlanTest(t)
	if !indexExists(t, db, "settlement_receipt_verdicts", "idx_srv_provider_outcome") {
		t.Fatal("missing idx_srv_provider_outcome after migration")
	}
}

// Both receipt summaries must be answered from idx_srv_provider_outcome
// alone. Falling back to idx_srv_provider_recent fetches verdict rows: every
// row of the provider for the unranged (default) read, every row in the window
// for a ranged read. The ranged read must also keep its received_at seek.
func TestSettlementReceiptSummariesQueryUsesCoveringProviderIndex(t *testing.T) {
	db := openBillingSchemaForPlanTest(t)
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	providers := []string{"provider-a", "provider-b"}

	query, args := settlementReceiptSummariesQuery(providers, from, to, false)
	plan := explainBillingPlan(t, db, query, args...)
	if !strings.Contains(plan, "settlement_receipt_verdicts USING COVERING INDEX idx_srv_provider_outcome (provider_id=?)") {
		t.Fatalf("unranged summary does not use the covering provider index:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN settlement_receipt_verdicts") {
		t.Fatalf("unranged summary scans settlement_receipt_verdicts:\n%s", plan)
	}

	query, args = settlementReceiptSummariesQuery(providers, from, to, true)
	plan = explainBillingPlan(t, db, query, args...)
	if !strings.Contains(plan, "settlement_receipt_verdicts USING COVERING INDEX idx_srv_provider_outcome (provider_id=? AND received_at_unix_ms>? AND received_at_unix_ms<?)") {
		t.Fatalf("ranged summary must seek its window on the covering provider index:\n%s", plan)
	}
}
