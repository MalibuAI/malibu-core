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
// lowest ids among rows still subscribed. UNIQUE(campaign, email_canonical)
// keeps one row per person. Times are fixed-width UTC strings
// (waitlistTimeLayout) so text comparison is time order.
//
// Confirmation email lifecycle: a row starts pending; the mailer claims it
// (sending, email_attempts+1), then marks it sent or failed. A failed row is
// retried up to a bound; a sending row whose claim went stale (the gateway
// stopped mid-send) is claimed again. Resend's idempotency key makes a
// repeated send of the same row a no-op.
const waitlistDDL = `
CREATE TABLE IF NOT EXISTS waitlist_signups (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	campaign TEXT NOT NULL,
	email TEXT NOT NULL,
	email_canonical TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	email_status TEXT NOT NULL DEFAULT 'pending' CHECK (email_status IN ('pending', 'sending', 'sent', 'failed')),
	email_attempts INTEGER NOT NULL DEFAULT 0 CHECK (email_attempts >= 0),
	email_provider_id TEXT NOT NULL DEFAULT '',
	email_updated_at TEXT NOT NULL DEFAULT '',
	unsubscribed_at TEXT NOT NULL DEFAULT '',
	UNIQUE (campaign, email_canonical)
);
CREATE INDEX IF NOT EXISTS idx_waitlist_signups_created ON waitlist_signups(created_at);
CREATE INDEX IF NOT EXISTS idx_waitlist_signups_email_status ON waitlist_signups(email_status, id);
`

// waitlistTimeLayout is fixed width, unlike RFC3339Nano, which drops
// trailing zeros and so does not sort as text.
const waitlistTimeLayout = "2006-01-02T15:04:05.000000000Z"

func encodeWaitlistTime(t time.Time) string { return t.UTC().Format(waitlistTimeLayout) }

func decodeWaitlistTime(s string) time.Time {
	t, _ := time.Parse(waitlistTimeLayout, s)
	return t
}

// InsertWaitlistSignup adds the address to the campaign. It returns
// storage.ErrQuotaExceeded, and stores nothing, when GlobalPerDay new rows
// were created in the 24 hours before Now; this is checked before the
// address is looked up, so a full day answers the same for a listed and an
// unlisted address. An address already listed keeps its row and place.
// An address that unsubscribed stays unsubscribed: anyone can submit any
// address, so a repeat signup must not undo the owner's opt-out or email
// them again. created reports a new row.
func (s *Store) InsertWaitlistSignup(ctx context.Context, req storage.WaitlistSignupRequest) (int64, bool, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	var recent int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM waitlist_signups WHERE created_at >= ?`,
		encodeWaitlistTime(req.Now.Add(-24*time.Hour))).Scan(&recent); err != nil {
		return 0, false, err
	}
	if req.GlobalPerDay <= 0 || recent >= req.GlobalPerDay {
		return 0, false, storage.ErrQuotaExceeded
	}

	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM waitlist_signups WHERE campaign = ? AND email_canonical = ?`,
		req.Campaign, req.Canonical).Scan(&id)
	switch {
	case err == nil:
		// Listed, or unsubscribed: an unsubscribe is final, so a repeat
		// signup changes nothing and sends nothing.
		return id, false, tx.Commit()
	case !errors.Is(err, sql.ErrNoRows):
		return 0, false, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO waitlist_signups(campaign, email, email_canonical, source, created_at)
		VALUES(?, ?, ?, ?, ?)`, req.Campaign, req.Email, req.Canonical, req.Source, encodeWaitlistTime(req.Now))
	if err != nil {
		return 0, false, err
	}
	if id, err = res.LastInsertId(); err != nil {
		return 0, false, err
	}
	return id, true, tx.Commit()
}

// ClaimWaitlistEmails marks up to c.Limit subscribed rows as sending and
// returns them, oldest signup first: pending rows, sending rows whose claim
// is older than c.StaleBefore, and failed rows last tried before
// c.RetryBefore below c.MaxAttempts. It claims no more than c.MaxPerDay
// less the send attempts already made since c.DayStart.
func (s *Store) ClaimWaitlistEmails(ctx context.Context, c storage.WaitlistClaim) ([]storage.WaitlistEmailJob, error) {
	if c.Limit <= 0 || c.MaxAttempts <= 0 || c.MaxPerDay <= 0 {
		return nil, nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var used int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM waitlist_signups
		WHERE email_status IN ('sending', 'sent', 'failed') AND email_updated_at >= ?`,
		encodeWaitlistTime(c.DayStart)).Scan(&used); err != nil {
		return nil, err
	}
	limit := min(c.Limit, c.MaxPerDay-used)
	if limit <= 0 {
		return nil, tx.Commit()
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, campaign, email, email_attempts, created_at FROM waitlist_signups
		WHERE unsubscribed_at = ''
		  AND (email_status = 'pending'
		       OR (email_status = 'sending' AND email_updated_at < ?)
		       OR (email_status = 'failed' AND email_updated_at < ? AND email_attempts < ?))
		ORDER BY id LIMIT ?`,
		encodeWaitlistTime(c.StaleBefore), encodeWaitlistTime(c.RetryBefore), c.MaxAttempts, limit)
	if err != nil {
		return nil, err
	}
	var jobs []storage.WaitlistEmailJob
	for rows.Next() {
		var j storage.WaitlistEmailJob
		var created string
		if err := rows.Scan(&j.ID, &j.Campaign, &j.Email, &j.Attempt, &created); err != nil {
			rows.Close()
			return nil, err
		}
		j.Attempt++
		j.CreatedAt = decodeWaitlistTime(created)
		jobs = append(jobs, j)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	now := encodeWaitlistTime(c.Now)
	for _, j := range jobs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE waitlist_signups SET email_status = 'sending', email_attempts = ?, email_updated_at = ?
			WHERE id = ?`, j.Attempt, now, j.ID); err != nil {
			return nil, err
		}
	}
	return jobs, tx.Commit()
}

// ReleaseWaitlistEmail hands a claimed row back to pending without using up
// an attempt: the send was not made, or the provider refused every send.
func (s *Store) ReleaseWaitlistEmail(ctx context.Context, id int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE waitlist_signups
		SET email_status = 'pending', email_attempts = MAX(email_attempts - 1, 0), email_updated_at = ?
		WHERE id = ? AND email_status = 'sending'`, encodeWaitlistTime(now), id)
	return err
}

// SetWaitlistEmailStatus records the outcome of a confirmation send.
func (s *Store) SetWaitlistEmailStatus(ctx context.Context, id int64, status, providerID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE waitlist_signups SET email_status = ?, email_provider_id = ?, email_updated_at = ?
		WHERE id = ?`, status, providerID, encodeWaitlistTime(now), id)
	return err
}

// UnsubscribeWaitlistSignup marks the row unsubscribed. It is idempotent and
// keeps the first unsubscribe time.
func (s *Store) UnsubscribeWaitlistSignup(ctx context.Context, id int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE waitlist_signups SET unsubscribed_at = ?
		WHERE id = ? AND unsubscribed_at = ''`, encodeWaitlistTime(now), id)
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
		w.CreatedAt = decodeWaitlistTime(created)
		if unsub != "" {
			w.UnsubscribedAt = decodeWaitlistTime(unsub)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
