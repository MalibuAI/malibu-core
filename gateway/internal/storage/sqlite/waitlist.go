package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// waitlistDDL holds launch waitlists (POST /v1/waitlist). Additive and
// unversioned, like emailNotificationsDDL: an older gateway ignores the
// table. The AUTOINCREMENT id is the signup order, so "first N" is the N
// lowest ids. UNIQUE(campaign, email_canonical) keeps one row per person:
// a repeat signup keeps its original place and sends no second email.
const waitlistDDL = `
CREATE TABLE IF NOT EXISTS waitlist_signups (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	campaign TEXT NOT NULL,
	email TEXT NOT NULL,
	email_canonical TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	email_status TEXT NOT NULL DEFAULT 'pending' CHECK (email_status IN ('pending', 'sent', 'failed', 'skipped')),
	email_provider_id TEXT NOT NULL DEFAULT '',
	email_updated_at TEXT NOT NULL DEFAULT '',
	unsubscribed_at TEXT NOT NULL DEFAULT '',
	UNIQUE (campaign, email_canonical)
);
CREATE INDEX IF NOT EXISTS idx_waitlist_signups_created ON waitlist_signups(created_at);
`

// InsertWaitlistSignup adds email to campaign unless the canonical address
// is already on it. It returns the row id and whether a row was created.
// globalPerDay caps new rows across all campaigns in the 24 hours before
// now; past it the call returns storage.ErrQuotaExceeded and stores nothing.
func (s *Store) InsertWaitlistSignup(ctx context.Context, campaign, email, canonical, source string, now time.Time, globalPerDay int) (int64, bool, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM waitlist_signups WHERE campaign = ? AND email_canonical = ?`, campaign, canonical).Scan(&id)
	if err == nil {
		return id, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	var recent int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM waitlist_signups WHERE created_at >= ?`,
		encodeTime(now.Add(-24*time.Hour))).Scan(&recent); err != nil {
		return 0, false, err
	}
	if globalPerDay <= 0 || recent >= globalPerDay {
		return 0, false, storage.ErrQuotaExceeded
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO waitlist_signups(campaign, email, email_canonical, source, created_at)
		VALUES(?, ?, ?, ?, ?)`, campaign, email, canonical, source, encodeTime(now))
	if err != nil {
		return 0, false, err
	}
	if id, err = res.LastInsertId(); err != nil {
		return 0, false, err
	}
	return id, true, tx.Commit()
}

// SetWaitlistEmailStatus records the outcome of a confirmation send.
func (s *Store) SetWaitlistEmailStatus(ctx context.Context, id int64, status, providerID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE waitlist_signups SET email_status = ?, email_provider_id = ?, email_updated_at = ?
		WHERE id = ?`, status, providerID, encodeTime(now), id)
	return err
}

// UnsubscribeWaitlistSignup marks the row unsubscribed. It is idempotent and
// keeps the first unsubscribe time.
func (s *Store) UnsubscribeWaitlistSignup(ctx context.Context, id int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE waitlist_signups SET unsubscribed_at = ?
		WHERE id = ? AND unsubscribed_at = ''`, encodeTime(now), id)
	return err
}

// ListWaitlistSignups returns campaign's signups in signup order, at most
// limit rows.
func (s *Store) ListWaitlistSignups(ctx context.Context, campaign string, limit int) ([]storage.WaitlistSignup, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, campaign, email, source, created_at, email_status, unsubscribed_at
		FROM waitlist_signups WHERE campaign = ? ORDER BY id LIMIT ?`, campaign, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WaitlistSignup
	for rows.Next() {
		var w storage.WaitlistSignup
		var created, unsub string
		if err := rows.Scan(&w.ID, &w.Campaign, &w.Email, &w.Source, &created, &w.EmailStatus, &unsub); err != nil {
			return nil, err
		}
		w.CreatedAt = decodeTime(created)
		if unsub != "" {
			w.UnsubscribedAt = decodeTime(unsub)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
