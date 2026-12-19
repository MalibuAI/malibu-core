package rollup

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const dailySeriesDays = 90

type dailyBucket struct {
	Day      time.Time
	Requests int64
	InTok    int64
	OutTok   int64
}

// completeDayWindow is the half-open UTC range [start, end) of complete
// days to publish. end is today's UTC midnight, so the open day is omitted.
// When sinceUnix is set, start moves forward to the first midnight that is
// entirely inside the rollup history.
func completeDayWindow(now time.Time, sinceUnix int64) (time.Time, time.Time) {
	now = now.UTC()
	end := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	start := end.AddDate(0, 0, -dailySeriesDays)
	if sinceUnix > 0 {
		since := time.Unix(sinceUnix, 0).UTC()
		first := time.Date(since.Year(), since.Month(), since.Day(), 0, 0, 0, 0, time.UTC)
		if since.After(first) {
			first = first.AddDate(0, 0, 1)
		}
		if first.After(start) {
			start = first
		}
	}
	if !start.Before(end) {
		return end, end
	}
	return start, end
}

func queryDailySeries(ctx context.Context, db *sql.DB, sinceUnix int64, now time.Time) ([]dailyBucket, error) {
	start, end := completeDayWindow(now, sinceUnix)
	if !start.Before(end) {
		return nil, nil
	}
	lo := at(start)
	if sinceUnix != 0 && time.Unix(sinceUnix, 0).After(start) {
		lo = at(time.Unix(sinceUnix, 0))
	}
	hi := at(end)
	byDay := map[string]dailyBucket{}
	lrcDays, err := queryWindow(ctx, db, lrcSource, groupDay, lo, hi, "", true)
	if err != nil {
		return nil, fmt.Errorf("daily select: %w", err)
	}
	for key, a := range lrcDays {
		byDay[key] = dailyBucket{Requests: a.Requests, InTok: a.PromptTokens, OutTok: a.CompletionTokens}
	}

	var routedReg sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('public.routed_billing_charges')`).Scan(&routedReg); err != nil {
		return nil, fmt.Errorf("daily routed check: %w", err)
	}
	if routedReg.Valid {
		routedDays, err := queryWindow(ctx, db, routedSource, groupDay, lo, hi, "", true)
		if err != nil {
			return nil, fmt.Errorf("daily routed select: %w", err)
		}
		for key, a := range routedDays {
			existing := byDay[key]
			existing.Requests += a.Requests
			existing.InTok += a.PromptTokens
			existing.OutTok += a.CompletionTokens
			byDay[key] = existing
		}
	}

	out := make([]dailyBucket, 0, dailySeriesDays)
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		if row, ok := byDay[key]; ok {
			row.Day = day
			out = append(out, row)
			continue
		}
		out = append(out, dailyBucket{Day: day})
	}
	return out, nil
}

func writeDailySeries(ctx context.Context, tx *sql.Tx, rows []dailyBucket) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM stats_timeseries_daily`); err != nil {
		return fmt.Errorf("daily clear: %w", err)
	}
	for _, row := range rows {
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO stats_timeseries_daily (day_start, requests, input_tokens, output_tokens)
            VALUES ($1::date, $2, $3, $4)
        `, row.Day.UTC().Format("2006-01-02"), row.Requests, row.InTok, row.OutTok); err != nil {
			return fmt.Errorf("daily insert: %w", err)
		}
	}
	return nil
}
