package billing

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

var sourceTestNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func insertRoutedLine(t *testing.T, db *sql.DB, account, requestID, funding, reason string, created time.Time, prompt, cached, completion, gross, bound int64) {
	t.Helper()
	hold := "h-" + requestID
	day := created.UTC().Format("2006-01-02")
	execActivity(t, db, `INSERT INTO routed_holds (hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
    completion_rate_per_mtok, global_multiplier_ppm, status, created_at)
VALUES (?, ?, ?, 'kimi-k3', 'kimi-k3', ?, ?, 100000, 100000, ?, 1000000, 250000, 3000000, 1000000, 'closed', ?)`,
		hold, account, requestID, funding, day, bound, created.UTC().Format(time.RFC3339Nano))
	execActivity(t, db, `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
    completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at)
VALUES (?, ?, ?, 'kimi-k3', 'kimi-k3', ?, ?, ?, ?, ?, 1000000, 250000, 3000000, 1000000, ?, ?, ?, ?)`,
		hold, requestID, account, funding, day, prompt, completion, cached, gross, gross, reason, created.Add(time.Second).UTC().Format(time.RFC3339Nano))
}

func TestRoutedActivityCostSavingsAndWindow(t *testing.T) {
	db, _ := openActivityChargesDB(t)
	ctx := context.Background()
	// 2750 charged; 3500 with every prompt token uncached: 750 saved.
	insertRoutedLine(t, db, "acct", "r-cache", "prepaid", "completed", sourceTestNow.Add(-time.Hour), 2000, 1000, 500, 2750, 10000)
	// A bound settlement (gross = bound, not the recomputed charge) has no
	// savings figure; allowance funding costs no prepaid balance.
	insertRoutedLine(t, db, "acct", "r-bound", "allowance", "upstream_error", sourceTestNow.Add(-50*time.Minute), 2000, 1000, 500, 10000, 10000)
	// The recomputed charge capped at the bound: savings are capped too.
	insertRoutedLine(t, db, "acct", "r-capped", "prepaid", "completed", sourceTestNow.Add(-40*time.Minute), 2000, 1000, 500, 2750, 3000)
	// Started before the window, by under a day and by over a day.
	insertRoutedLine(t, db, "acct", "r-old", "prepaid", "completed", sourceTestNow.Add(-25*time.Hour), 1, 0, 1, 4, 10000)
	insertRoutedLine(t, db, "acct", "r-older", "prepaid", "completed", sourceTestNow.Add(-72*time.Hour), 1, 0, 1, 4, 10000)
	insertRoutedLine(t, db, "other", "r-other", "prepaid", "completed", sourceTestNow.Add(-time.Minute), 1, 0, 1, 4, 10000)

	page, err := ListRoutedActivity(ctx, db, "acct", ActivitySourceQuery{Since: sourceTestNow.Add(-24 * time.Hour), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 3 || page.More {
		t.Fatalf("rows = %+v", page)
	}
	byID := map[string]ActivitySourceRow{}
	for _, r := range page.Rows {
		byID[r.RequestID] = r
	}
	if r := byID["r-cache"]; !r.OK || *r.CostCredits != 2750 || r.CacheSavingsCredits == nil || *r.CacheSavingsCredits != 750 {
		t.Fatalf("r-cache = %+v", r)
	}
	if r := byID["r-bound"]; r.OK || r.FailureReason != "provider_error" || r.CostCredits != nil || r.CacheSavingsCredits != nil {
		t.Fatalf("r-bound = %+v", r)
	}
	if r := byID["r-capped"]; r.CacheSavingsCredits == nil || *r.CacheSavingsCredits != 250 {
		t.Fatalf("r-capped = %+v", r)
	}
	if page.Rows[0].RequestID != "r-capped" || page.Rows[2].RequestID != "r-cache" {
		t.Fatalf("order = %s, %s", page.Rows[0].RequestID, page.Rows[2].RequestID)
	}
	// Paging below a position, and the More flag.
	first, err := ListRoutedActivity(ctx, db, "acct", ActivitySourceQuery{Since: sourceTestNow.Add(-24 * time.Hour), Limit: 1})
	if err != nil || len(first.Rows) != 1 || !first.More {
		t.Fatalf("first = %+v %v", first, err)
	}
	rest, err := ListRoutedActivity(ctx, db, "acct", ActivitySourceQuery{Since: sourceTestNow.Add(-24 * time.Hour), Limit: 5, Before: first.Rows[0].ChargeID})
	if err != nil || len(rest.Rows) != 2 || rest.More || rest.Rows[0].RequestID != "r-bound" {
		t.Fatalf("rest = %+v %v", rest, err)
	}
	// The window bound is exact at the second.
	edge, err := ListRoutedActivity(ctx, db, "acct", ActivitySourceQuery{Since: sourceTestNow.Add(-time.Hour), Limit: 10})
	if err != nil || len(edge.Rows) != 3 {
		t.Fatalf("row at the window's start dropped: %+v %v", edge, err)
	}
	edge, err = ListRoutedActivity(ctx, db, "acct", ActivitySourceQuery{Since: sourceTestNow.Add(-time.Hour + time.Second), Limit: 10})
	if err != nil || len(edge.Rows) != 2 {
		t.Fatalf("row before the window's start listed: %+v %v", edge, err)
	}
}

func TestRoutedCacheSavingsRejectsUnreproducedCharge(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		prompt, cached, completion int64
		gross, bound               int64
		want                       *int64
	}{
		{"no cache", 1000, 0, 0, 1000, 10000, int64Ref(0)},
		{"restated", 2000, 1000, 500, 2749, 10000, nil},
		{"cached over prompt", 10, 11, 0, 0, 10000, nil},
	} {
		got := routedCacheSavings(tc.prompt, tc.cached, 0, tc.completion, 1000000, 250000, 0, 3000000, 1000000, 0, tc.bound, tc.gross)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: savings = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMediaActivityOutcomes(t *testing.T) {
	db, _ := openActivityChargesDB(t)
	ctx := context.Background()
	add := func(id, kind, funding, outcome, key string, held, billed int64, at time.Time) {
		day := at.UTC().Format("2006-01-02")
		ts := at.UTC().Format(time.RFC3339Nano)
		execActivity(t, db, `INSERT INTO media_holds (hold_id, account_id, request_id, model, kind, size, funding, day,
    max_units, unit_credits, bound_credits, rate_card_sha256, key_id, status, created_at)
VALUES (?, 'acct', ?, 'm', ?, 's', ?, ?, ?, 100, ?, 'sha', ?, 'closed', ?)`, "h-"+id, id, kind, funding, day, held, held*100, key, ts)
		execActivity(t, db, `INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, funding, day,
    held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at)
VALUES (?, ?, 'acct', 'm', ?, 's', ?, ?, ?, ?, 100, ?, ?, ?, ?, ?, ?)`, "h-"+id, id, kind, funding, day, held, billed, held*100, billed*100, (held-billed)*100, billed*100, outcome, ts)
	}
	add("ok", "image", "prepaid", "succeeded", "k1", 2, 2, sourceTestNow.Add(-4*time.Minute))
	add("free", "image", "allowance", "succeeded", "", 1, 1, sourceTestNow.Add(-3*time.Minute))
	add("slow", "video", "prepaid", "timed_out", "k1", 5, 0, sourceTestNow.Add(-2*time.Minute))
	add("bad", "video", "prepaid", "failed", "k2", 5, 0, sourceTestNow.Add(-time.Minute))
	// A voice segment held ahead and never used is not listed.
	add("ahead", "realtime", "prepaid", "cancelled", "k1", 60, 0, sourceTestNow.Add(-time.Minute))
	page, err := ListMediaActivity(ctx, db, "acct", ActivitySourceQuery{Since: sourceTestNow.Add(-time.Hour), Limit: 10})
	if err != nil || len(page.Rows) != 4 {
		t.Fatalf("page = %+v %v", page, err)
	}
	got := []string{}
	for _, r := range page.Rows {
		cost := "nil"
		if r.CostCredits != nil {
			cost = fmt.Sprint(*r.CostCredits)
		}
		got = append(got, fmt.Sprintf("%s:%s:%v:%s:%s:%s", r.RequestID, r.Kind, r.OK, r.FailureReason, cost, r.KeyID))
	}
	want := "bad:video:false:request_failed:0:k2,slow:video:false:provider_timeout:0:k1,free:image:true::nil:,ok:image:true::200:k1"
	if strings.Join(got, ",") != want {
		t.Fatalf("rows = %s\nwant  %s", strings.Join(got, ","), want)
	}
	page, err = ListMediaActivity(ctx, db, "acct", ActivitySourceQuery{Since: sourceTestNow.Add(-time.Hour), Limit: 10, KeyID: "k1", Status: "error"})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].RequestID != "slow" {
		t.Fatalf("filtered = %+v %v", page, err)
	}
}

type recordingQueryer struct {
	ActivityQueryer
	queries []recordedQuery
}

type recordedQuery struct {
	sql  string
	args []any
}

func (r *recordingQueryer) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	r.queries = append(r.queries, recordedQuery{q, args})
	return r.ActivityQueryer.QueryContext(ctx, q, args...)
}

func (r *recordingQueryer) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	r.queries = append(r.queries, recordedQuery{q, args})
	return r.ActivityQueryer.QueryRowContext(ctx, q, args...)
}

// Every lane read is an index read: no scan of a charge or hold table, no
// temporary sort, and the window bound on the (account_id, funding, day)
// index, with and without planner statistics (the coordinator never runs
// ANALYZE).
func TestActivitySourceReadsUseIndexes(t *testing.T) {
	for _, analyzed := range []bool{false, true} {
		db, _ := openActivityChargesDB(t)
		ctx := context.Background()
		for i := 0; i < 3; i++ {
			insertRoutedLine(t, db, "acct", fmt.Sprintf("r%d", i), "prepaid", "completed", sourceTestNow.Add(-time.Duration(i)*time.Minute), 1, 0, 1, 4, 10000)
		}
		if analyzed {
			execActivity(t, db, `ANALYZE`)
		}
		rec := &recordingQueryer{ActivityQueryer: db}
		q := ActivitySourceQuery{Since: sourceTestNow.Add(-time.Hour), Limit: 2, Before: 1 << 40, KeyID: "k", Models: []string{"kimi-k3"}, Status: "ok"}
		if _, err := ListRoutedActivity(ctx, rec, "acct", q); err != nil {
			t.Fatal(err)
		}
		if _, err := ListMediaActivity(ctx, rec, "acct", q); err != nil {
			t.Fatal(err)
		}
		if _, err := ActivitySourceModels(ctx, rec, "acct", q.Since, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := SpilledRequestIDs(ctx, rec, "acct", []string{"r0", "r1"}, 1<<40, q.Since, nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ActivitySourceCeilings(ctx, rec); err != nil {
			t.Fatal(err)
		}
		checked, bounds := 0, 0
		for _, rq := range rec.queries {
			if strings.Contains(rq.sql, "sqlite_master") {
				continue
			}
			plan := explainQueryPlan(t, db, rq.sql, rq.args...)
			for _, bad := range []string{"SCAN c ", "SCAN h ", "SCAN routed_billing_charges", "SCAN media_billing_charges", "SCAN prk", "USE TEMP B-TREE FOR ORDER BY"} {
				if strings.Contains(plan+" ", bad) {
					t.Errorf("analyzed=%v %s\nplan: %s", analyzed, rq.sql, plan)
				}
			}
			if strings.Contains(rq.sql, "MIN(charge_id)") {
				bounds++
				if !strings.Contains(plan, "COVERING INDEX idx_routed_charges_account ") && !strings.Contains(plan, "COVERING INDEX idx_media_charges_account ") {
					t.Errorf("analyzed=%v window bound off the day index: %s", analyzed, plan)
				}
			}
			checked++
		}
		if checked < 8 || bounds < 2 {
			t.Fatalf("checked %d lane queries, %d window bounds", checked, bounds)
		}
	}
}

// A fleet attempt is hidden as spilled over only when the walk lists its
// routed row: the account's own line item, below the walk's routed
// snapshot, admitted in the window.
func TestSpilledRequestIDsBounds(t *testing.T) {
	db, _ := openActivityChargesDB(t)
	ctx := context.Background()
	insertRoutedLine(t, db, "acct", "in", "prepaid", "completed", sourceTestNow.Add(-time.Minute), 1, 0, 1, 4, 10000)
	insertRoutedLine(t, db, "other", "foreign", "prepaid", "completed", sourceTestNow.Add(-time.Minute), 1, 0, 1, 4, 10000)
	insertRoutedLine(t, db, "acct", "old", "prepaid", "completed", sourceTestNow.Add(-3*time.Hour), 1, 0, 1, 4, 10000)
	insertRoutedLine(t, db, "acct", "late", "prepaid", "completed", sourceTestNow.Add(-time.Minute), 1, 0, 1, 4, 10000)
	routed, _, err := ActivitySourceCeilings(ctx, db)
	if err != nil || routed != 5 {
		t.Fatalf("ceiling = %d %v", routed, err)
	}
	got, err := SpilledRequestIDs(ctx, db, "acct", []string{"in", "foreign", "old", "late", "missing"}, 4, sourceTestNow.Add(-time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got["in"] {
		t.Fatalf("spilled = %v, want only in", got)
	}
	// Under a model filter, only a routed row of a matching spelling hides.
	for models, want := range map[string]int{"kimi-k3": 1, "other-model": 0} {
		got, err := SpilledRequestIDs(ctx, db, "acct", []string{"in"}, 4, sourceTestNow.Add(-time.Hour), []string{models})
		if err != nil || len(got) != want {
			t.Fatalf("models %s: spilled = %v %v", models, got, err)
		}
	}
}
