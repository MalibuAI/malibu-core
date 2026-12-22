package rollup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/rs/zerolog"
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
//   - raw rows for whole hours that are still dirty;
//   - for the ledger, an exact COUNT(DISTINCT request_id) over requests with
//     two or more qualifying rows (stats_lrc_multi_requests).
//
// Each source row's tokens and credits are counted exactly once, from its
// bucket or from itself. Request counts: bucket and raw parts count only
// requests with a single qualifying row (so each such request is in exactly
// one part), and the multi-row part counts the rest with a real DISTINCT over
// the whole window and group. The sum equals the raw COUNT(DISTINCT
// request_id) for every window and grouping. Routed request_id is UNIQUE, so
// routed needs no multi-row part.
//
// The authenticated-provider join is applied to bucket rows and raw rows
// alike, at read time, so it tracks provider_tokens as before.

// bucketDefinitionVersion must equal v_version in
// stats_rollup_install_hourly_buckets() (migration 037). Bump both, in a new
// migration that re-runs the install, whenever the bucket definition changes:
// the source qualify predicate, a token/credit expression, or the columns the
// update triggers watch. TestBucketDefinitionPinned fails until you do.
const bucketDefinitionVersion = 1

// dirtyHoursPerTick and dirtyRefreshBudget bound the bucket refresh the
// overview tick does before reading. In steady state only the current hour
// and a few corrected hours are dirty; after install every historical hour
// is, and the backlog drains over the first ticks.
const (
	dirtyHoursPerTick  = 1000
	dirtyRefreshBudget = 10 * time.Second
	// refreshLockTimeout bounds how long one hour's refresh waits behind a
	// mirror transaction holding that hour's dirty row. On timeout the hour
	// stays dirty (readers keep reading it raw) and the refresh moves on.
	refreshLockTimeout = "5s"
)

// hourlyRefreshLockKey namespaces the per-(source, hour) transaction
// advisory lock that serialises concurrent refreshers of the same hour
// (for example two coordinators overlapping during a deploy).
const hourlyRefreshLockKey int32 = 17037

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
	multiTable  string // requests with >1 qualifying row, or "" when request_id is unique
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
	multiTable:  "stats_lrc_multi_requests",
	triggers:    []string{"stats_lrc_hourly_dirty_ins_del", "stats_lrc_hourly_dirty_upd", "stats_lrc_hourly_truncate"},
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
	triggers:    []string{"stats_routed_hourly_dirty_ins_del", "stats_routed_hourly_dirty_upd", "stats_routed_hourly_truncate"},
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

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// bucketsReady reports whether the source's buckets can be read: the bucket
// and bookkeeping tables exist, every trigger exists and is enabled, and the
// source was installed with this binary's bucket definition version. Triggers
// and the version are only written by stats_rollup_install_hourly_buckets(),
// which also marks every existing hour dirty in the same transaction, so a
// ready source has buckets plus a dirty set that cover every source row.
func bucketsReady(ctx context.Context, db queryer, src hourlySource) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `
        SELECT CASE WHEN to_regclass('public.'||$1) IS NULL
                      OR to_regclass('public.stats_rollup_hourly_dirty') IS NULL
                      OR to_regclass('public.stats_rollup_hourly_meta') IS NULL
                      OR ($5 <> '' AND to_regclass('public.'||$5) IS NULL)
                    THEN 0
                    WHEN COALESCE((SELECT definition_version FROM stats_rollup_hourly_meta
                                    WHERE source = $4), -1) <> $6
                    THEN 0
                    ELSE (SELECT COUNT(*)
                            FROM pg_trigger
                           WHERE tgrelid = to_regclass('public.'||$2)
                             AND tgname = ANY($3)
                             AND tgenabled <> 'D'
                             AND NOT tgisinternal)
               END
    `, src.bucketTable, src.table, pq.Array(src.triggers), src.name, src.multiTable, bucketDefinitionVersion).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == len(src.triggers), nil
}

func groupKeySQL(src hourlySource, g groupBy, providerCol, tsExpr string) string {
	switch g {
	case groupProvider:
		if src.providerCol != "" {
			return providerCol
		}
	case groupDay:
		return "((" + tsExpr + ") AT TIME ZONE 'UTC')::date::TEXT"
	}
	return "''::TEXT"
}

func sourceFrom(src hourlySource, lead string) string {
	from := src.table + " " + src.alias
	if lead != "" {
		from = lead + " JOIN " + from + " ON " + src.alias + ".request_id = " + leadRequestCol
	}
	if src.authJoin {
		from += " JOIN " + authenticatedProvidersRelation + " pt ON pt.provider_id = " + src.providerCol
	}
	return from
}

const leadRequestCol = "mr.request_id"

// rawAggSelect returns a SELECT over raw source rows matching `where`,
// grouped by the requested key, with the bucket column shape. With
// singleOnly, the request count skips requests listed in the multi-row table
// (they are counted by multiAggSelect).
func rawAggSelect(src hourlySource, g groupBy, where string, singleOnly bool) string {
	requests := "COUNT(DISTINCT " + src.alias + ".request_id)"
	if singleOnly && src.multiTable != "" {
		requests = "COUNT(DISTINCT " + src.alias + ".request_id) FILTER (WHERE NOT EXISTS (SELECT 1 FROM " +
			src.multiTable + " m WHERE m.request_id = " + src.alias + ".request_id))"
	}
	return `SELECT ` + groupKeySQL(src, g, src.providerCol, src.tsCol) + ` AS k,
               ` + requests + `::BIGINT AS requests,
               COALESCE(SUM(` + src.promptExpr + `), 0)::BIGINT AS prompt_tokens,
               COALESCE(SUM(` + src.complExpr + `), 0)::BIGINT AS completion_tokens,
               COALESCE(SUM(` + src.creditsExpr + `), 0)::BIGINT AS credits,
               MIN(` + src.tsCol + `) AS first_ts,
               MAX(` + src.tsCol + `) AS last_ts
          FROM ` + sourceFrom(src, "") + `
         WHERE ` + src.qualify + ` AND ` + where + `
         GROUP BY 1`
}

// multiAggSelect counts, exactly, the multi-row requests that have a
// qualifying row in [lo, hi), per group key. Only the request column is
// non-zero: those rows' tokens and credits are in the other parts.
func multiAggSelect(src hourlySource, g groupBy, lo, hi timeBound, providerID string, args *sqlArgs) string {
	mrPred := []string{}
	if hi.ok {
		mrPred = append(mrPred, "m.first_ts < "+args.add(hi.t))
	}
	if lo.ok {
		mrPred = append(mrPred, "m.last_ts >= "+args.add(lo.t))
	}
	lead := "(SELECT m.request_id FROM " + src.multiTable + " m"
	if len(mrPred) > 0 {
		lead += " WHERE " + strings.Join(mrPred, " AND ")
	}
	lead += ") mr"
	where := rangePred(src.tsCol, lo, hi, args) + providerFilter(src, src.providerCol, providerID, args)
	return `SELECT ` + groupKeySQL(src, g, src.providerCol, src.tsCol) + ` AS k,
               COUNT(DISTINCT ` + src.alias + `.request_id)::BIGINT AS requests,
               0::BIGINT AS prompt_tokens,
               0::BIGINT AS completion_tokens,
               0::BIGINT AS credits,
               NULL::TIMESTAMPTZ AS first_ts,
               NULL::TIMESTAMPTZ AS last_ts
          FROM ` + sourceFrom(src, lead) + `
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
		return rawAggSelect(src, g, where, false), args.vals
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
		return rawAggSelect(src, g, where, false), args.vals
	}

	parts := []string{}

	// 1. Clean whole-hour buckets.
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
	parts = append(parts, `SELECT `+groupKeySQL(src, g, "h.provider_id", "h.hour_start")+` AS k,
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
		parts = append(parts, rawAggSelect(src, g, where, true))
	}
	if hi.ok && fullHi.t.Before(hi.t) {
		where := rangePred(src.tsCol, fullHi, hi, args) + providerFilter(src, src.providerCol, providerID, args)
		parts = append(parts, rawAggSelect(src, g, where, true))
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
          CROSS JOIN LATERAL (`+rawAggSelect(src, g, where, true)+`) x`)

	// 4. Multi-row requests, counted exactly over the whole window.
	if src.multiTable != "" {
		parts = append(parts, multiAggSelect(src, g, lo, hi, providerID, args))
	}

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
// sources, oldest first, each in its own short transaction, and stops once
// budget has elapsed (checked between hours; each hour's lock wait is bounded
// by refreshLockTimeout). Readers stay correct whether or not this runs; it
// only moves hours from the raw path to buckets.
func refreshDirtyHours(ctx context.Context, db *sql.DB, maxHours int, budget time.Duration) (int, error) {
	deadline := time.Now().Add(budget)
	done := 0
	var firstErr error
	for _, src := range []hourlySource{lrcSource, routedSource} {
		if done >= maxHours || time.Now().After(deadline) {
			break
		}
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
		failures := 0
		for _, h := range hours {
			if time.Now().After(deadline) {
				return done, firstErr
			}
			if err := refreshHour(ctx, db, src, h); err != nil {
				if isLockTimeout(err) {
					// The hour stays dirty and is read raw; retry next tick.
					continue
				}
				if firstErr == nil {
					firstErr = fmt.Errorf("%s refresh %s: %w", src.name, h.UTC().Format(time.RFC3339), err)
				}
				// Skip a failing hour so later hours still drain, but give
				// up on the source after a few errors (likely systemic, e.g.
				// a missing grant) and move on to the other source.
				failures++
				if failures >= maxRefreshFailuresPerSource {
					break
				}
				continue
			}
			done++
		}
	}
	return done, firstErr
}

func isLockTimeout(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "55P03"
}

// refreshHour recomputes one bucket hour in a READ COMMITTED transaction.
// Deleting the dirty row first takes its row lock: a writer that marked this
// hour and has not committed holds that lock, so the DELETE waits, and the
// recompute statements that follow (new snapshot per statement) see the
// writer's rows. A writer that marks the hour after the DELETE waits for this
// transaction and re-inserts the dirty row, so the hour is recomputed again
// later. The advisory lock serialises two refreshers of the same hour.
func refreshHour(ctx context.Context, db *sql.DB, src hourlySource, hour time.Time) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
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
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '`+refreshLockTimeout+`'`); err != nil {
		return fmt.Errorf("set lock_timeout: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`,
		hourlyRefreshLockKey, src.name+"|"+hour.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("refresh lock: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stats_rollup_hourly_dirty WHERE source = $1 AND hour_start = $2`, src.name, hour); err != nil {
		return fmt.Errorf("clear dirty: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+src.bucketTable+` WHERE hour_start = $1`, hour); err != nil {
		return fmt.Errorf("clear bucket: %w", err)
	}
	requests := "COUNT(DISTINCT " + src.alias + ".request_id)"
	if src.multiTable != "" {
		requests = "COUNT(DISTINCT " + src.alias + ".request_id) FILTER (WHERE NOT EXISTS (SELECT 1 FROM " +
			src.multiTable + " m WHERE m.request_id = " + src.alias + ".request_id))"
	}
	var q string
	if src.providerCol != "" {
		q = `INSERT INTO ` + src.bucketTable + ` (hour_start, provider_id, requests, prompt_tokens, completion_tokens, provider_credits, first_ts, last_ts)
             SELECT $1::TIMESTAMPTZ, ` + src.providerCol + `,
                    ` + requests + `,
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
                    ` + requests + `,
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

// bucketStateLog rate-limits the "reading raw rows" warning per source.
var bucketStateLog = struct {
	sync.Mutex
	lastRawWarn map[string]time.Time
}{lastRawWarn: map[string]time.Time{}}

const rawFallbackWarnEvery = 15 * time.Minute

// maxRefreshFailuresPerSource bounds non-lock errors per source per tick.
const maxRefreshFailuresPerSource = 3

// multiRequestsWarnAt is the stats_lrc_multi_requests size above which the
// exact multi-row part of all-time reads is worth revisiting: it scans the
// whole list every tick.
const multiRequestsWarnAt = 50000

// logBucketState reports, after the overview tick's refresh, any source still
// on the raw path (rate-limited warning: cost grows with history again) and
// any remaining dirty backlog (info, while the post-install backlog drains).
func logBucketState(ctx context.Context, db *sql.DB, logger zerolog.Logger, refreshed int) {
	now := time.Now()
	for _, src := range []hourlySource{lrcSource, routedSource} {
		ok, err := bucketsReady(ctx, db, src)
		if err != nil {
			logger.Warn().Err(err).Str("source", src.name).Msg("stats rollup hourly bucket check failed")
			continue
		}
		if !ok {
			bucketStateLog.Lock()
			last := bucketStateLog.lastRawWarn[src.name]
			warn := now.Sub(last) >= rawFallbackWarnEvery
			if warn {
				bucketStateLog.lastRawWarn[src.name] = now
			}
			bucketStateLog.Unlock()
			if warn {
				logger.Warn().
					Str("event", "stats_rollup_hourly_buckets_unavailable").
					Str("source", src.name).
					Int("definition_version", bucketDefinitionVersion).
					Msg("stats rollup reads raw rows for this source; run stats-migrate, or SELECT stats_rollup_install_hourly_buckets() after the mirrored table exists")
			}
			continue
		}
		if src.multiTable != "" {
			var est int64
			if err := db.QueryRowContext(ctx, `SELECT GREATEST(reltuples, 0)::BIGINT FROM pg_class WHERE oid = to_regclass($1)`, "public."+src.multiTable).Scan(&est); err == nil && est > multiRequestsWarnAt {
				bucketStateLog.Lock()
				key := src.name + ":multi"
				warn := now.Sub(bucketStateLog.lastRawWarn[key]) >= rawFallbackWarnEvery
				if warn {
					bucketStateLog.lastRawWarn[key] = now
				}
				bucketStateLog.Unlock()
				if warn {
					logger.Warn().
						Str("event", "stats_rollup_multi_requests_large").
						Str("source", src.name).
						Int64("multi_requests_estimate", est).
						Msg("stats rollup multi-row request list is large; all-time reads scan it every tick")
				}
			}
		}
		var backlog int64
		var oldest sql.NullTime
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(hour_start) FROM stats_rollup_hourly_dirty WHERE source = $1`, src.name).Scan(&backlog, &oldest); err != nil {
			logger.Warn().Err(err).Str("source", src.name).Msg("stats rollup hourly backlog check failed")
			continue
		}
		// The current hour is normally dirty; report only a real backlog.
		if backlog > 2 {
			ev := logger.Info().
				Str("event", "stats_rollup_hourly_backlog").
				Str("source", src.name).
				Int64("dirty_hours", backlog).
				Int("refreshed_this_tick", refreshed)
			if oldest.Valid {
				ev = ev.Time("oldest_dirty_hour", oldest.Time)
			}
			ev.Msg("stats rollup hourly buckets still draining")
		}
	}
}
