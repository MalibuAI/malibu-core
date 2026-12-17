package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SignupSummary counts signup_events (append-only, one row per created
// account) per provider over all time and per UTC day from since's UTC
// date onward (the bound is the bare date, which sorts before every
// timestamp on that day, fractional seconds included).
// created_at is RFC 3339 UTC text, so its first ten characters are the UTC
// date and string comparison orders it. Both reads share one read
// transaction so the daily counts never exceed the all-time counts.
func (s *Store) SignupSummary(ctx context.Context, since time.Time) (storage.SignupSummary, error) {
	out := storage.SignupSummary{
		AllTimeByProvider: map[string]int{},
		DailyByProvider:   map[string]map[string]int{},
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return storage.SignupSummary{}, err
	}
	defer tx.Rollback()
	all, err := tx.QueryContext(ctx, `SELECT provider, COUNT(*) FROM signup_events GROUP BY provider`)
	if err != nil {
		return storage.SignupSummary{}, err
	}
	for all.Next() {
		var provider string
		var n int
		if err := all.Scan(&provider, &n); err != nil {
			all.Close()
			return storage.SignupSummary{}, err
		}
		out.AllTimeByProvider[provider] = n
	}
	if err := all.Err(); err != nil {
		all.Close()
		return storage.SignupSummary{}, err
	}
	all.Close()
	daily, err := tx.QueryContext(ctx, `
		SELECT substr(created_at, 1, 10) AS day, provider, COUNT(*)
		FROM signup_events WHERE created_at >= ?
		GROUP BY day, provider`, since.UTC().Format(time.DateOnly))
	if err != nil {
		return storage.SignupSummary{}, err
	}
	defer daily.Close()
	for daily.Next() {
		var day, provider string
		var n int
		if err := daily.Scan(&day, &provider, &n); err != nil {
			return storage.SignupSummary{}, err
		}
		if out.DailyByProvider[day] == nil {
			out.DailyByProvider[day] = map[string]int{}
		}
		out.DailyByProvider[day][provider] = n
	}
	return out, daily.Err()
}
