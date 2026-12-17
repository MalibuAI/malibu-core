package billing

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// plannerStatsShape gives each indexed column a distinct-value count for a
// synthetic sqlite_stat1, so plans can be checked against production-sized
// statistics without production data.
type plannerStatsShape func(column string, rows int64) int64

func plausibleStatsShape(column string, rows int64) int64 {
	return syntheticDistinct(column, rows, false)
}

// skewedStatsShape models the worst case the codebase already guards
// against: one dominant provider, account and status value.
func skewedStatsShape(column string, rows int64) int64 {
	return syntheticDistinct(column, rows, true)
}

func syntheticDistinct(column string, rows int64, skew bool) int64 {
	c := strings.ToLower(column)
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(c, p) {
				return true
			}
		}
		return false
	}
	pick := func(plausible, skewed int64) int64 {
		if skew {
			return skewed
		}
		return plausible
	}
	switch {
	case has("scope_hash", "account_scope"):
		return pick(2000, 2)
	case c == "id" || has("request_id", "hash", "digest", "nonce", "_key", "signature", "credit_id", "hold_id", "session_id", "event_id", "payment_id"):
		return rows
	case has("attempt"):
		return 2
	case has("provider"):
		return pick(50, 3)
	case has("account", "payer", "owner", "wallet", "user", "buyer", "seller"):
		return pick(2000, 2)
	case has("model"):
		return 30
	case has("hour"):
		return rows / 100
	case has("ts", "time", "_at", "utc", "unix", "created", "received"):
		return rows
	case has("status", "kind", "mode", "flag", "closed", "settled", "quarantined", "outcome", "result", "state", "type", "source", "reason", "fault", "overlapping"):
		return pick(4, 2)
	}
	return 100
}

// injectPlannerStats replaces sqlite_stat1 with synthetic statistics for every
// index (a million rows in ledger, settlement, routed and request tables, a
// thousand elsewhere; partial indexes hold a hundredth of their table) and
// reloads them into the connection.
func injectPlannerStats(t *testing.T, db *sql.DB, shape plannerStatsShape) {
	t.Helper()
	type index struct{ name, table, sql string }
	rows, err := db.Query(`SELECT name, tbl_name, COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND tbl_name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var indexes []index
	for rows.Next() {
		var ix index
		if err := rows.Scan(&ix.name, &ix.table, &ix.sql); err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, ix)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM sqlite_stat1`); err != nil {
		t.Fatal(err)
	}
	for _, ix := range indexes {
		n := int64(1000)
		for _, p := range []string{"request_log", "ledger_", "settlement_", "routed_", "prepaid_", "provider_earnings_rollup"} {
			if strings.Contains(ix.table, p) {
				n = 1000000
			}
		}
		if strings.Contains(strings.ToUpper(ix.sql), " WHERE ") {
			n /= 100
		}
		cols, err := db.Query(`SELECT COALESCE(name, '') FROM pragma_index_info(?)`, ix.name)
		if err != nil {
			t.Fatal(err)
		}
		stat := []string{fmt.Sprint(n)}
		product := int64(1)
		for cols.Next() {
			var col string
			if err := cols.Scan(&col); err != nil {
				t.Fatal(err)
			}
			product *= max(shape(col, n), 1)
			stat = append(stat, fmt.Sprint(max(n/min(product, n), 1)))
		}
		if err := cols.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES (?, ?, ?)`, ix.table, ix.name, strings.Join(stat, " ")); err != nil {
			t.Fatal(err)
		}
	}
	var statRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_stat1`).Scan(&statRows); err != nil {
		t.Fatal(err)
	}
	if statRows != len(indexes) {
		t.Fatalf("sqlite_stat1 rows=%d want one per index (%d)", statRows, len(indexes))
	}
	if _, err := db.Exec(`ANALYZE sqlite_schema`); err != nil {
		t.Fatal(err)
	}
}

// The coordinator runs PRAGMA optimize periodically, so sqlite_stat1 will
// exist. The hot reads pinned by stats-less plan tests must keep their
// indexes under production-sized statistics too, both plausible and skewed.
func TestHotReadPlansHoldWithPlannerStats(t *testing.T) {
	store, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.DB()
	if _, err := NewStore(db); err != nil {
		t.Fatal(err)
	}
	// The real job first: it must run on the migrated schema and leave a
	// sqlite_stat1 table behind.
	for i := 0; i < 200; i++ {
		if _, err := db.Exec(`INSERT INTO provider_earnings_rollup(provider_id, bucket_hour, model, payable_count, payable_credits, fault_count) VALUES (?, ?, 'm', 1, 1, 0)`, fmt.Sprintf("p-%d", i%7), fmt.Sprintf("2026-12-01T%02d", i%24)+fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := sqliteutil.OptimizePlannerStats(context.Background(), db, 100*time.Millisecond, 0); err != nil {
		t.Fatal(err)
	}
	if !tableExistsForPlannerStats(t, db, "sqlite_stat1") {
		t.Fatal("PRAGMA optimize left no sqlite_stat1")
	}

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	unranged, unrangedArgs := settlementReceiptSummariesQuery([]string{"provider-a", "provider-b"}, from, to, false)
	ranged, rangedArgs := settlementReceiptSummariesQuery([]string{"provider-a", "provider-b"}, from, to, true)
	cutoff := from.Format(time.RFC3339Nano)
	checks := []struct {
		name  string
		query string
		args  []any
		want  string
	}{
		{"unranged receipt summary", unranged, unrangedArgs, "USING COVERING INDEX idx_srv_provider_outcome (provider_id=?)"},
		{"ranged receipt summary", ranged, rangedArgs, "USING COVERING INDEX idx_srv_provider_outcome (provider_id=? AND received_at_unix_ms>? AND received_at_unix_ms<?)"},
		{"stale hold list", listStaleRoutedHoldsSQL, []any{cutoff, 100}, "USING INDEX idx_routed_holds_active_created (created_at<?)"},
		{"stale hold count", countStaleRoutedHoldsSQL, []any{cutoff}, "USING COVERING INDEX idx_routed_holds_active_created (created_at<?)"},
		{"provider payable window", `SELECT COALESCE(SUM(provider_credits), 0) FROM spec022_payable_request_credits WHERE provider_id = ? AND ts_utc >= ? AND ts_utc < ?`, []any{"provider-a", sqliteTimeText(from), sqliteTimeText(to)}, "SEARCH lrc USING INDEX idx_lrc_provider_ts (provider_id=? AND ts_utc>? AND ts_utc<?)"},
		{"last paid request", `SELECT ts_utc FROM spec022_payable_request_credits WHERE provider_id=? AND ts_utc >= ? AND provider_credits > 0 ORDER BY ts_utc DESC LIMIT 1`, []any{"provider-a", sqliteTimeText(from)}, "SEARCH lrc USING INDEX idx_lrc_provider_ts (provider_id=? AND ts_utc>?)"},
		{"settled rollups by provider", `SELECT hour_utc, model, SUM(provider_credits) FROM ledger_settled_rollups WHERE provider_id = ? AND hour_utc >= ? GROUP BY 1, 2`, []any{"provider-a", "2026-12-01T00"}, "USING INDEX idx_lsr_provider_hour (provider_id=? AND hour_utc>?)"},
		{"earnings rollup buckets", `SELECT bucket_hour, model, payable_credits FROM provider_earnings_rollup WHERE provider_id = ?`, []any{"provider-a"}, "USING PRIMARY KEY (provider_id=?)"},
	}
	for _, shape := range []struct {
		name string
		fn   plannerStatsShape
	}{{"plausible", plausibleStatsShape}, {"skewed", skewedStatsShape}} {
		injectPlannerStats(t, db, shape.fn)
		for _, c := range checks {
			plan := explainPlanForPlannerStats(t, db, c.query, c.args...)
			if !strings.Contains(plan, c.want) {
				t.Errorf("%s stats: %s lost its index (want %q):\n%s", shape.name, c.name, c.want, plan)
			}
		}
	}
}

func tableExistsForPlannerStats(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func explainPlanForPlannerStats(t *testing.T, db *sql.DB, query string, args ...any) string {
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
