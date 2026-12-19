package rollup

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Hourly buckets (migration 037).
//
// The overview and leaderboard ticks need sums over the mirrored ledger for
// long windows (all history, 90 days, 30 days). Reading raw rows made each
// tick cost grow with total history. Instead, the rollup keeps one row per
// (UTC hour, provider) in stats_lrc_hourly and one per hour in
// stats_routed_hourly. A row trigger on each mirrored table marks the hour of
// every changed row in stats_rollup_hourly_dirty.
//
// A windowed read [lo, hi) is ONE statement (one snapshot) made of:
//
//   - buckets for the whole hours inside the window that are not dirty;
//   - raw rows for the partial hours at either edge;
//   - raw rows for whole hours that are still dirty.
//
// Each source row is therefore counted exactly once, from its bucket or from
// itself. The authenticated-provider join is applied to bucket rows and raw
// rows alike, at read time, so it tracks provider_tokens as before.
//
// One documented difference from the raw queries: `requests` is
// COUNT(DISTINCT request_id) per bucket, summed. It equals the raw global
// COUNT(DISTINCT request_id) unless one request has qualifying rows in two
// different (hour, provider) buckets. Routed request_id is UNIQUE, and the
// mirrored ledger currently has no request with two qualifying rows, so the
// results match.

// dirtyHoursPerTick and dirtyRefreshBudget bound the bucket refresh the
// overview tick does before reading. In steady state only the current hour
// and a few corrected hours are dirty; after install every historical hour
// is, and the backlog drains over the first ticks.
const (
	dirtyHoursPerTick  = 1000
	dirtyRefreshBudget = 10 * time.Second
)

// hourlySource describes one mirrored table and its bucket table.
type hourlySource struct {
	name        string // stats_rollup_hourly_dirty.source
	table       string
	alias       string
	tsCol       string // qualified with alias
	qualify     string // qualifying-row predicate on alias
	authJoin    bool   // join the authenticated-provider relation on provider_id
	providerCol string // qualified provider column, or "" when the source has none
	promptExpr  string
	complExpr   string
	creditsExpr string
	bucketTable string
	triggers    []string
}

var lrcSource = hourlySource{
	name:        "lrc",
	table:       "ledger_request_credits",
	alias:       "lrc",
	tsCol:       "lrc.ts_utc",
	qualify:     "lrc.fault_flag = 'none' AND lrc.quarantined = FALSE",
	authJoin:    true,
	providerCol: "lrc.provider_id",
	promptExpr:  effectivePromptTokensSQL("lrc"),
	complExpr:   effectiveCompletionTokensSQL("lrc"),
	creditsExpr: "lrc.provider_credits",
	bucketTable: "stats_lrc_hourly",
	triggers:    []string{"stats_lrc_hourly_dirty_ins_del", "stats_lrc_hourly_dirty_upd"},
}

var routedSource = hourlySource{
	name:        "routed",
	table:       "routed_billing_charges",
	alias:       "rbc",
	tsCol:       "rbc.charged_at",
	qualify:     "rbc.settle_reason IN ('completed', 'stream_error_with_usage', 'stream_truncated_with_usage', 'client_disconnect_with_usage')",
	promptExpr:  "rbc.prompt_tokens",
	complExpr:   "rbc.completion_tokens",
	creditsExpr: "0",
	bucketTable: "stats_routed_hourly",
	triggers:    []string{"stats_routed_hourly_dirty_ins_del", "stats_routed_hourly_dirty_upd"},
}

// windowAgg is the summed result for one group key.
type windowAgg struct {
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	Credits          int64
	FirstTS          sql.NullTime
	LastTS           sql.NullTime
}

type groupBy int

const (
	groupTotal groupBy = iota
	groupProvider
	groupDay
)

// timeBound is an optional window edge. The zero value means unbounded.
type timeBound struct {
	t  time.Time
	ok bool
}

func at(t time.Time) timeBound { return timeBound{t: t.UTC(), ok: true} }

// unixLowerBound turns the legacy `$n = 0 OR EXTRACT(EPOCH FROM ts) >= $n`
// convention into a bound: 0 means unbounded. EXTRACT(EPOCH) is exact, so
// `EXTRACT(EPOCH FROM ts) >= s` holds exactly when `ts >= to_timestamp(s)`.
func unixLowerBound(sec int64) timeBound {
	if sec == 0 {
		return timeBound{}
	}
	return at(time.Unix(sec, 0))
}

func floorHour(t time.Time) time.Time { return t.UTC().Truncate(time.Hour) }

func ceilHour(t time.Time) time.Time {
	f := floorHour(t)
	if f.Equal(t.UTC()) {
		return f
	}
	return f.Add(time.Hour)
}

// sqlArgs collects positional parameters.
type sqlArgs struct{ vals []any }

func (a *sqlArgs) add(v any) string {
	a.vals = append(a.vals, v)
	return fmt.Sprintf("$%d", len(a.vals))
}

// bucketsReady reports whether the source's bucket table and both dirty-mark
// triggers exist and are enabled. Triggers are only created by
// stats_rollup_install_hourly_buckets(), which also marks every existing hour
// dirty in the same transaction, so their presence means the buckets plus the
// dirty set cover every source row.
func bucketsReady(ctx context.Context, db queryer, src hourlySource) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `
        SELECT CASE WHEN to_regclass('public.'||$1) IS NULL
                      OR to_regclass('public.stats_rollup_hourly_dirty') IS NULL
                    THEN 0
                    ELSE (SELECT COUNT(*)
                            FROM pg_trigger
                           WHERE tgrelid = to_regclass('public.'||$2)
                             AND tgname = ANY($3)
                             AND tgenabled <> 'D'
                             AND NOT tgisinternal)
               END
    `, src.bucketTable, src.table, pq.Array(src.triggers)).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == len(src.triggers), nil
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// rawAggSelect returns a SELECT over raw source rows matching `where`,
// grouped by the requested key, with the bucket column shape.
func rawAggSelect(src hourlySource, g groupBy, where string) string {
	key := "''::TEXT"
	switch g {
	case groupProvider:
		if src.providerCol != "" {
			key = src.providerCol
		}
	case groupDay:
		key = "((" + src.tsCol + ") AT TIME ZONE 'UTC')::date::TEXT"
	}
	from := src.table + " " + src.alias
	if src.authJoin {
		from += " JOIN " + authenticatedProvidersRelation + " pt ON pt.provider_id = " + src.providerCol
	}
	return `SELECT ` + key + ` AS k,
               COUNT(DISTINCT ` + src.alias + `.request_id)::BIGINT AS requests,
               COALESCE(SUM(` + src.promptExpr + `), 0)::BIGINT AS prompt_tokens,
               COALESCE(SUM(` + src.complExpr + `), 0)::BIGINT AS completion_tokens,
               COALESCE(SUM(` + src.creditsExpr + `), 0)::BIGINT AS credits,
               MIN(` + src.tsCol + `) AS first_ts,
               MAX(` + src.tsCol + `) AS last_ts
          FROM ` + from + `
         WHERE ` + src.qualify + ` AND ` + where + `
         GROUP BY 1`
}

// providerFilter returns an extra predicate restricting to one provider.
func providerFilter(src hourlySource, col, providerID string, args *sqlArgs) string {
	if providerID == "" || src.providerCol == "" {
		return ""
	}
	return " AND " + col + " = " + args.add(providerID)
}

// rangePred renders `col >= lo AND col < hi` for optional bounds.
func rangePred(col string, lo, hi timeBound, args *sqlArgs) string {
	parts := []string{}
	if lo.ok {
		parts = append(parts, col+" >= "+args.add(lo.t))
	}
	if hi.ok {
		parts = append(parts, col+" < "+args.add(hi.t))
	}
	if len(parts) == 0 {
		return "TRUE"
	}
	return strings.Join(parts, " AND ")
}

// buildWindowQuery returns the single-statement windowed aggregate. With
// useBuckets false it is a plain raw aggregate (sargable time predicates).
func buildWindowQuery(src hourlySource, g groupBy, lo, hi timeBound, providerID string, useBuckets bool) (string, []any) {
	args := &sqlArgs{}
	if !useBuckets {
		where := rangePred(src.tsCol, lo, hi, args) + providerFilter(src, src.providerCol, providerID, args)
		return rawAggSelect(src, g, where), args.vals
	}

	// Whole-hour span [fullLo, fullHi) inside [lo, hi).
	var fullLo, fullHi timeBound
	if lo.ok {
		fullLo = at(ceilHour(lo.t))
	}
	if hi.ok {
		fullHi = at(floorHour(hi.t))
	}
	if fullLo.ok && fullHi.ok && !fullLo.t.Before(fullHi.t) {
		// No whole hour inside the window: raw only.
		where := rangePred(src.tsCol, lo, hi, args) + providerFilter(src, src.providerCol, providerID, args)
		return rawAggSelect(src, g, where), args.vals
	}

	parts := []string{}

	// 1. Clean whole-hour buckets.
	bKey := "''::TEXT"
	switch g {
	case groupProvider:
		if src.providerCol != "" {
			bKey = "h.provider_id"
		}
	case groupDay:
		bKey = "(h.hour_start AT TIME ZONE 'UTC')::date::TEXT"
	}
	bFrom := src.bucketTable + " h"
	if src.authJoin {
		bFrom += " JOIN " + authenticatedProvidersRelation + " pt ON pt.provider_id = h.provider_id"
	}
	bCredits := "0::BIGINT"
	bFirst, bLast := "NULL::TIMESTAMPTZ", "NULL::TIMESTAMPTZ"
	if src.providerCol != "" {
		bCredits = "COALESCE(SUM(h.provider_credits), 0)::BIGINT"
		bFirst, bLast = "MIN(h.first_ts)", "MAX(h.last_ts)"
	}
	srcName := args.add(src.name)
	parts = append(parts, `SELECT `+bKey+` AS k,
               COALESCE(SUM(h.requests), 0)::BIGINT AS requests,
               COALESCE(SUM(h.prompt_tokens), 0)::BIGINT AS prompt_tokens,
               COALESCE(SUM(h.completion_tokens), 0)::BIGINT AS completion_tokens,
               `+bCredits+` AS credits,
               `+bFirst+` AS first_ts,
               `+bLast+` AS last_ts
          FROM `+bFrom+`
         WHERE `+rangePred("h.hour_start", fullLo, fullHi, args)+providerFilter(src, "h.provider_id", providerID, args)+`
           AND NOT EXISTS (SELECT 1 FROM stats_rollup_hourly_dirty d
                            WHERE d.source = `+srcName+` AND d.hour_start = h.hour_start)
         GROUP BY 1`)

	// 2. Raw rows in the partial hours at each edge.
	if lo.ok && lo.t.Before(fullLo.t) {
		where := rangePred(src.tsCol, lo, fullLo, args) + providerFilter(src, src.providerCol, providerID, args)
		parts = append(parts, rawAggSelect(src, g, where))
	}
	if hi.ok && fullHi.t.Before(hi.t) {
		where := rangePred(src.tsCol, fullHi, hi, args) + providerFilter(src, src.providerCol, providerID, args)
		parts = append(parts, rawAggSelect(src, g, where))
	}

	// 3. Raw rows in whole hours that are still dirty, one LATERAL
	// aggregate per dirty hour so each is a ts-index range probe whatever
	// the planner thinks of the outer window. Dirty hours are distinct and
	// do not overlap, so each source row is read at most once.
	dirtyRange := rangePred("d.hour_start", fullLo, fullHi, args)
	where := src.tsCol + " >= dh.hour_start AND " + src.tsCol + " < dh.hour_start + INTERVAL '1 hour'" +
		providerFilter(src, src.providerCol, providerID, args)
	parts = append(parts, `SELECT x.* FROM (SELECT d.hour_start FROM stats_rollup_hourly_dirty d
                            WHERE d.source = `+srcName+` AND `+dirtyRange+`) dh
          CROSS JOIN LATERAL (`+rawAggSelect(src, g, where)+`) x`)

	q := `SELECT k,
                 SUM(requests)::BIGINT,
                 SUM(prompt_tokens)::BIGINT,
                 SUM(completion_tokens)::BIGINT,
                 SUM(credits)::BIGINT,
                 MIN(first_ts),
                 MAX(last_ts)
            FROM (` + strings.Join(parts, "\n UNION ALL \n") + `) u
           GROUP BY k`
	return q, args.vals
}

// queryWindow runs the windowed aggregate for src. It uses buckets when they
// are installed and falls back to raw rows otherwise.
func queryWindow(ctx context.Context, db queryer, src hourlySource, g groupBy, lo, hi timeBound, providerID string, allowBuckets bool) (map[string]windowAgg, error) {
	useBuckets := false
	if allowBuckets {
		ok, err := bucketsReady(ctx, db, src)
		if err != nil {
			return nil, fmt.Errorf("%s buckets check: %w", src.name, err)
		}
		useBuckets = ok
	}
	q, args := buildWindowQuery(src, g, lo, hi, providerID, useBuckets)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]windowAgg{}
	for rows.Next() {
		var k string
		var a windowAgg
		if err := rows.Scan(&k, &a.Requests, &a.PromptTokens, &a.CompletionTokens, &a.Credits, &a.FirstTS, &a.LastTS); err != nil {
			return nil, err
		}
		out[k] = a
	}
	return out, rows.Err()
}

// refreshDirtyHours recomputes up to maxHours dirty hours across both
// sources, oldest first, each in its own short transaction. It stops early
// when the context's deadline is near or budget elapses. Readers stay correct
// whether or not this runs; it only moves hours from the raw path to buckets.
func refreshDirtyHours(ctx context.Context, db *sql.DB, maxHours int, budget time.Duration) (int, error) {
	deadline := time.Now().Add(budget)
	done := 0
	for _, src := range []hourlySource{lrcSource, routedSource} {
		ok, err := bucketsReady(ctx, db, src)
		if err != nil {
			return done, fmt.Errorf("%s buckets check: %w", src.name, err)
		}
		if !ok {
			continue
		}
		rows, err := db.QueryContext(ctx, `
            SELECT hour_start FROM stats_rollup_hourly_dirty
             WHERE source = $1
             ORDER BY hour_start
             LIMIT $2`, src.name, maxHours-done)
		if err != nil {
			return done, fmt.Errorf("%s dirty list: %w", src.name, err)
		}
		var hours []time.Time
		for rows.Next() {
			var h time.Time
			if err := rows.Scan(&h); err != nil {
				rows.Close()
				return done, err
			}
			hours = append(hours, h)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return done, err
		}
		for _, h := range hours {
			if time.Now().After(deadline) {
				return done, nil
			}
			if err := refreshHour(ctx, db, src, h); err != nil {
				return done, fmt.Errorf("%s refresh %s: %w", src.name, h.UTC().Format(time.RFC3339), err)
			}
			done++
		}
		if done >= maxHours {
			return done, nil
		}
	}
	return done, nil
}

// refreshHour recomputes one bucket hour. Deleting the dirty row first takes
// its row lock: a writer that marked this hour and has not committed holds
// that lock, so the DELETE waits, and the recompute statement that follows
// (READ COMMITTED, new snapshot) sees the writer's rows. A writer that marks
// the hour after the DELETE waits for this transaction and re-inserts the
// dirty row, so the hour is recomputed again later.
func refreshHour(ctx context.Context, db *sql.DB, src hourlySource, hour time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	hour = hour.UTC()
	end := hour.Add(time.Hour)
	if _, err := tx.ExecContext(ctx, `DELETE FROM stats_rollup_hourly_dirty WHERE source = $1 AND hour_start = $2`, src.name, hour); err != nil {
		return fmt.Errorf("clear dirty: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+src.bucketTable+` WHERE hour_start = $1`, hour); err != nil {
		return fmt.Errorf("clear bucket: %w", err)
	}
	var q string
	if src.providerCol != "" {
		q = `INSERT INTO ` + src.bucketTable + ` (hour_start, provider_id, requests, prompt_tokens, completion_tokens, provider_credits, first_ts, last_ts)
             SELECT $1::TIMESTAMPTZ, ` + src.providerCol + `,
                    COUNT(DISTINCT ` + src.alias + `.request_id),
                    COALESCE(SUM(` + src.promptExpr + `), 0),
                    COALESCE(SUM(` + src.complExpr + `), 0),
                    COALESCE(SUM(` + src.creditsExpr + `), 0),
                    MIN(` + src.tsCol + `), MAX(` + src.tsCol + `)
               FROM ` + src.table + ` ` + src.alias + `
              WHERE ` + src.qualify + ` AND ` + src.tsCol + ` >= $1::TIMESTAMPTZ AND ` + src.tsCol + ` < $2::TIMESTAMPTZ
              GROUP BY ` + src.providerCol
	} else {
		q = `INSERT INTO ` + src.bucketTable + ` (hour_start, requests, prompt_tokens, completion_tokens)
             SELECT $1::TIMESTAMPTZ,
                    COUNT(DISTINCT ` + src.alias + `.request_id),
                    COALESCE(SUM(` + src.promptExpr + `), 0),
                    COALESCE(SUM(` + src.complExpr + `), 0)
               FROM ` + src.table + ` ` + src.alias + `
              WHERE ` + src.qualify + ` AND ` + src.tsCol + ` >= $1::TIMESTAMPTZ AND ` + src.tsCol + ` < $2::TIMESTAMPTZ
             HAVING COUNT(*) > 0`
	}
	if _, err := tx.ExecContext(ctx, q, hour, end); err != nil {
		return fmt.Errorf("recompute: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}
