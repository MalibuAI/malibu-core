package rollup

import (
	"context"
	"database/sql"
	"time"
)

// LeaderboardRowForTest is the exported shape of `leaderboardRow`
// for integration-test assertions. The integration suite lives
// outside this package and cannot reach unexported types, so this
// is the narrow seam used by Shape C content-equality tests and
// visibility-default fixtures.
//
// USD fields use the same FloatString(2) format the rollup writes
// to Postgres so tests can compare strings rather than re-parsing
// big.Rat. Tokens / Jobs / RankX mirror the storage columns.
//
// Round-5 CODE r5 MEDIUM 1 fix (Shape C content-equality) and
// ARCH r5 HIGH 1 fix (visibility seam) both consume this.
type LeaderboardRowForTest struct {
	ProviderID         string
	Pseudonym          string
	EarningsTotalUSD   string
	EarningsWorkUSD    string
	EarningsRewardsUSD string
	Tokens             int64
	Jobs               int64
	Bucket             string
	RankEarnings       int
	RankTokens         int
	RankJobs           int
	VisibilityMode     string
	VisibilityBlocked  bool
}

// ComputeLeaderboardRowsForTest runs the production `compute…`
// path and returns its deterministic output for assertion. Tests
// use this to prove the rebuild's post-commit storage equals
// the recompute output column-for-column.
//
// `now` must be the same value the production rebuild would use
// (`time.Now().UTC()` at tick time). Production callers MUST NOT
// invoke this — use the package-private `runNightlyRebuild` /
// `runLeaderboardTick` instead.
func ComputeLeaderboardRowsForTest(ctx context.Context, db *sql.DB, cfg Config, window string, now time.Time) ([]LeaderboardRowForTest, error) {
	rows, err := computeLeaderboardRows(ctx, db, cfg, window, now, false)
	if err != nil {
		return nil, err
	}
	out := make([]LeaderboardRowForTest, 0, len(rows))
	for _, r := range rows {
		out = append(out, LeaderboardRowForTest{
			ProviderID:         r.ProviderID,
			Pseudonym:          r.Pseudonym,
			EarningsTotalUSD:   r.EarningsTotalUSD.FloatString(2),
			EarningsWorkUSD:    r.EarningsWorkUSD.FloatString(2),
			EarningsRewardsUSD: r.EarningsRewardsUSD.FloatString(2),
			Tokens:             r.Tokens,
			Jobs:               r.Jobs,
			Bucket:             r.Bucket,
			RankEarnings:       r.RankEarnings,
			RankTokens:         r.RankTokens,
			RankJobs:           r.RankJobs,
			VisibilityMode:     r.VisibilityMode,
			VisibilityBlocked:  r.VisibilityBlocked,
		})
	}
	return out, nil
}

// WindowAggForTest is the exported shape of windowAgg.
type WindowAggForTest struct {
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	Credits          int64
	FirstTS          *time.Time
	LastTS           *time.Time
}

// WindowAggregatesForTest runs the windowed aggregate (buckets.go) for
// source "lrc" or "routed", grouped by "total", "provider" or "day". A nil
// bound is unbounded. buckets=false forces the raw-row query; buckets=true
// uses buckets when installed. Production callers MUST NOT use this.
func WindowAggregatesForTest(ctx context.Context, db *sql.DB, source, group string, lo, hi *time.Time, providerID string, buckets bool) (map[string]WindowAggForTest, error) {
	src := lrcSource
	if source == "routed" {
		src = routedSource
	}
	g := groupTotal
	switch group {
	case "provider":
		g = groupProvider
	case "day":
		g = groupDay
	}
	var l, h timeBound
	if lo != nil {
		l = at(*lo)
	}
	if hi != nil {
		h = at(*hi)
	}
	aggs, err := queryWindow(ctx, db, src, g, l, h, providerID, buckets)
	if err != nil {
		return nil, err
	}
	out := make(map[string]WindowAggForTest, len(aggs))
	for k, a := range aggs {
		r := WindowAggForTest{Requests: a.Requests, PromptTokens: a.PromptTokens, CompletionTokens: a.CompletionTokens, Credits: a.Credits}
		if a.FirstTS.Valid {
			t := a.FirstTS.Time.UTC()
			r.FirstTS = &t
		}
		if a.LastTS.Valid {
			t := a.LastTS.Time.UTC()
			r.LastTS = &t
		}
		out[k] = r
	}
	return out, nil
}

// BucketsReadyForTest reports whether the hourly buckets are installed for
// source "lrc" or "routed".
func BucketsReadyForTest(ctx context.Context, db *sql.DB, source string) (bool, error) {
	src := lrcSource
	if source == "routed" {
		src = routedSource
	}
	return bucketsReady(ctx, db, src)
}

// RefreshDirtyHoursForTest drains up to maxHours dirty hours.
func RefreshDirtyHoursForTest(ctx context.Context, db *sql.DB, maxHours int) (int, error) {
	return refreshDirtyHours(ctx, db, maxHours, time.Minute)
}

// WindowQueryForTest returns the SQL and args the bucket read path would run
// (for EXPLAIN in benchmarks).
func WindowQueryForTest(source, group string, lo, hi *time.Time, providerID string) (string, []any) {
	src := lrcSource
	if source == "routed" {
		src = routedSource
	}
	g := groupTotal
	switch group {
	case "provider":
		g = groupProvider
	case "day":
		g = groupDay
	}
	var l, h timeBound
	if lo != nil {
		l = at(*lo)
	}
	if hi != nil {
		h = at(*hi)
	}
	return buildWindowQuery(src, g, l, h, providerID, true)
}
