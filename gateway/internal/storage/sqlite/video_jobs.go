package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// video_jobs holds asynchronous video job metadata (SPEC-006-R033). The
// table is additive and unversioned, like owner_instance: an older binary
// sharing or rolling back onto this database ignores it (its open jobs are
// then refunded by the coordinator's media hold reaper).
const videoJobsTableDDL = `CREATE TABLE IF NOT EXISTS video_jobs (
	job_id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	key_id TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL UNIQUE,
	hold_id TEXT NOT NULL,
	model TEXT NOT NULL,
	size TEXT NOT NULL,
	seconds INTEGER NOT NULL,
	upstream_base TEXT NOT NULL DEFAULT '',
	upstream_id TEXT NOT NULL DEFAULT '',
	upstream_misses INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL CHECK(status IN ('queued','in_progress','completed','failed','cancelled')),
	close_outcome TEXT NOT NULL DEFAULT '' CHECK(close_outcome IN ('','succeeded','failed','cancelled','timed_out')),
	progress INTEGER NOT NULL DEFAULT 0,
	error_code TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	deadline_at INTEGER NOT NULL,
	completed_at INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER NOT NULL DEFAULT 0,
	next_poll_at INTEGER NOT NULL DEFAULT 0,
	lease_owner TEXT NOT NULL DEFAULT '',
	lease_until INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL,
	version INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_video_jobs_account_created ON video_jobs(account_id, created_at, job_id);
CREATE INDEX IF NOT EXISTS idx_video_jobs_open ON video_jobs(next_poll_at) WHERE status IN ('queued','in_progress');
CREATE INDEX IF NOT EXISTS idx_video_jobs_account_open ON video_jobs(account_id) WHERE status IN ('queued','in_progress') AND close_outcome = '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_video_jobs_upstream ON video_jobs(upstream_base, upstream_id) WHERE upstream_id != '';
CREATE INDEX IF NOT EXISTS idx_video_jobs_terminal_updated ON video_jobs(updated_at) WHERE status NOT IN ('queued','in_progress');`

func (s *Store) ensureVideoJobsTable(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, videoJobsTableDDL)
	return err
}

const videoJobColumns = `job_id, account_id, key_id, request_id, hold_id, model, size, seconds, upstream_base, upstream_id,
	upstream_misses, status, close_outcome, progress, error_code, created_at, deadline_at, completed_at, expires_at, next_poll_at,
	lease_owner, lease_until, updated_at, version`

func videoMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func videoFromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

func scanVideoJob(r rowScanner) (storage.VideoJob, error) {
	var j storage.VideoJob
	var created, deadline, completed, expires, nextPoll, leaseUntil, updated int64
	err := r.Scan(&j.JobID, &j.AccountID, &j.KeyID, &j.RequestID, &j.HoldID, &j.Model, &j.Size, &j.Seconds,
		&j.UpstreamBase, &j.UpstreamID, &j.UpstreamMisses, &j.Status, &j.CloseOutcome, &j.Progress, &j.ErrorCode, &created, &deadline, &completed,
		&expires, &nextPoll, &j.LeaseOwner, &leaseUntil, &updated, &j.Version)
	if err != nil {
		return storage.VideoJob{}, err
	}
	j.CreatedAt, j.DeadlineAt, j.CompletedAt, j.ExpiresAt = videoFromMS(created), videoFromMS(deadline), videoFromMS(completed), videoFromMS(expires)
	j.NextPollAt, j.LeaseUntil, j.UpdatedAt = videoFromMS(nextPoll), videoFromMS(leaseUntil), videoFromMS(updated)
	return j, nil
}

// openVideoJob is an open job whose close is not decided yet: the jobs the
// caps count (a decided refund is already over for the buyer).
const openVideoJob = `status IN ('queued','in_progress') AND close_outcome = ''`

// InsertVideoJob stores a new job only while the account has fewer than
// perAccount and the gateway fewer than total open jobs. The check and the
// insert are one statement, so concurrent creates cannot overshoot.
//
// The insert commits with synchronous=FULL (gateway.db otherwise runs
// NORMAL): the caller seals the job's journal admit record once the row
// exists, so the row must be as durable as that journal.
func (s *Store) InsertVideoJob(ctx context.Context, j storage.VideoJob, perAccount, total int) (bool, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA synchronous = FULL`); err != nil {
		return false, err
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA synchronous = NORMAL`) }()
	res, err := conn.ExecContext(ctx, `INSERT INTO video_jobs (`+videoJobColumns+`)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0
		WHERE (SELECT COUNT(*) FROM video_jobs WHERE account_id = ? AND `+openVideoJob+`) < ?
		  AND (SELECT COUNT(*) FROM video_jobs WHERE `+openVideoJob+`) < ?`,
		j.JobID, j.AccountID, j.KeyID, j.RequestID, j.HoldID, j.Model, j.Size, j.Seconds, j.UpstreamBase, j.UpstreamID,
		j.UpstreamMisses, j.Status,
		j.CloseOutcome, j.Progress, j.ErrorCode, videoMS(j.CreatedAt), videoMS(j.DeadlineAt), videoMS(j.CompletedAt), videoMS(j.ExpiresAt),
		videoMS(j.NextPollAt), j.LeaseOwner, videoMS(j.LeaseUntil), videoMS(j.UpdatedAt),
		j.AccountID, perAccount, total)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// CountOpenVideoJobs returns the open jobs of an account and in total.
func (s *Store) CountOpenVideoJobs(ctx context.Context, accountID string) (int, int, error) {
	var account, total int
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM video_jobs WHERE account_id = ? AND `+openVideoJob+`),
		(SELECT COUNT(*) FROM video_jobs WHERE `+openVideoJob+`)`, accountID).Scan(&account, &total)
	return account, total, err
}

// CountRecentVideoJobs returns how many jobs the account created since
// since, and how many of its jobs were cancelled since then.
func (s *Store) CountRecentVideoJobs(ctx context.Context, accountID string, since time.Time) (int, int, error) {
	var created, cancelled int
	// Every job ends within its 4 h maximum timeout plus the close, so a
	// cancel since then belongs to a job created at most 6 h before; that
	// bound keeps both counts on the (account_id, created_at) index.
	err := s.db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN close_outcome = 'cancelled' AND updated_at >= ? THEN 1 ELSE 0 END), 0)
		FROM video_jobs WHERE account_id = ? AND created_at >= ?`,
		videoMS(since), videoMS(since), accountID, videoMS(since.Add(-6*time.Hour))).Scan(&created, &cancelled)
	return created, cancelled, err
}

// VideoJobsDue reports, without taking the write lock, whether any open job
// is due for a poll at now.
func (s *Store) VideoJobsDue(ctx context.Context, now time.Time) (bool, error) {
	var due bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM video_jobs WHERE status IN ('queued','in_progress') AND next_poll_at <= ?)`, videoMS(now)).Scan(&due)
	return due, err
}

// VideoJobStats summarizes open jobs for metrics.
func (s *Store) VideoJobStats(ctx context.Context, now time.Time) (storage.VideoJobStats, error) {
	var st storage.VideoJobStats
	var oldestClose, earliestDeadline sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN close_outcome != '' THEN 1 ELSE 0 END), 0),
		MIN(CASE WHEN close_outcome != '' THEN updated_at END),
		MIN(CASE WHEN close_outcome = '' THEN deadline_at END)
		FROM video_jobs WHERE status IN ('queued','in_progress')`).Scan(&st.Open, &st.PendingClose, &oldestClose, &earliestDeadline)
	if err != nil {
		return st, err
	}
	// A pending close is re-sent every few seconds and its row rewritten,
	// so its age is measured from its decision: updated_at only moves on a
	// reschedule, which keeps this a lower bound.
	if oldestClose.Valid {
		st.OldestPendingClose = max(0, now.Sub(videoFromMS(oldestClose.Int64)))
	}
	if earliestDeadline.Valid {
		st.Overdue = max(0, now.Sub(videoFromMS(earliestDeadline.Int64)))
	}
	return st, nil
}

// MarkVideoContentDeleted ends a completed job's download window at at (the
// buyer deleted the video). Billing is unchanged.
func (s *Store) MarkVideoContentDeleted(ctx context.Context, jobID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE video_jobs SET expires_at = ?, updated_at = ?, version = version + 1
		WHERE job_id = ? AND status = 'completed' AND (expires_at = 0 OR expires_at > ?)`, videoMS(at), videoMS(at), jobID, videoMS(at))
	return err
}

// GetVideoJob returns a job by id, or storage.ErrNotFound.
func (s *Store) GetVideoJob(ctx context.Context, jobID string) (storage.VideoJob, error) {
	return s.getVideoJob(ctx, `job_id = ?`, jobID)
}

// GetVideoJobByRequest returns a job by its media request id, or
// storage.ErrNotFound.
func (s *Store) GetVideoJobByRequest(ctx context.Context, requestID string) (storage.VideoJob, error) {
	return s.getVideoJob(ctx, `request_id = ?`, requestID)
}

func (s *Store) getVideoJob(ctx context.Context, where string, arg string) (storage.VideoJob, error) {
	j, err := scanVideoJob(s.db.QueryRowContext(ctx, `SELECT `+videoJobColumns+` FROM video_jobs WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return storage.VideoJob{}, storage.ErrNotFound
	}
	return j, err
}

// ListVideoJobs returns an account's jobs newest first, after the job
// afterJobID (exclusive) when it is set and belongs to the account. Jobs the
// upstream never accepted (no upstream id) are not listed: their create
// answered an error and the buyer never received their id.
func (s *Store) ListVideoJobs(ctx context.Context, accountID, afterJobID string, limit int) ([]storage.VideoJob, error) {
	query := `SELECT ` + videoJobColumns + ` FROM video_jobs WHERE account_id = ? AND upstream_id != ''`
	args := []any{accountID}
	if afterJobID != "" {
		var created int64
		err := s.db.QueryRowContext(ctx, `SELECT created_at FROM video_jobs WHERE job_id = ? AND account_id = ?`, afterJobID, accountID).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		query += ` AND (created_at < ? OR (created_at = ? AND job_id < ?))`
		args = append(args, created, created, afterJobID)
	}
	query += ` ORDER BY created_at DESC, job_id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.VideoJob
	for rows.Next() {
		j, err := scanVideoJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ClaimVideoJobs leases up to limit open jobs that are due for a poll and
// not leased by another live owner, and returns them with the new lease.
func (s *Store) ClaimVideoJobs(ctx context.Context, owner string, now, leaseUntil time.Time, limit int) ([]storage.VideoJob, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT job_id FROM video_jobs
		WHERE status IN ('queued','in_progress') AND next_poll_at <= ? AND (lease_until <= ? OR lease_owner = ?)
		ORDER BY next_poll_at LIMIT ?`, videoMS(now), videoMS(now), owner, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]storage.VideoJob, 0, len(ids))
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE video_jobs SET lease_owner = ?, lease_until = ?, version = version + 1 WHERE job_id = ?`,
			owner, videoMS(leaseUntil), id); err != nil {
			return nil, err
		}
		j, err := scanVideoJob(tx.QueryRowContext(ctx, `SELECT `+videoJobColumns+` FROM video_jobs WHERE job_id = ?`, id))
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateVideoJob writes the job's mutable fields if its version is still
// j.Version, and reports whether it did. A terminal job is never changed.
func (s *Store) UpdateVideoJob(ctx context.Context, j storage.VideoJob) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE video_jobs SET upstream_id = ?, upstream_misses = ?, status = ?, close_outcome = ?, progress = ?,
		error_code = ?, completed_at = ?, expires_at = ?, next_poll_at = ?, lease_owner = ?, lease_until = ?, updated_at = ?,
		version = version + 1
		WHERE job_id = ? AND version = ? AND status IN ('queued','in_progress')`,
		j.UpstreamID, j.UpstreamMisses, j.Status, j.CloseOutcome, j.Progress, j.ErrorCode, videoMS(j.CompletedAt), videoMS(j.ExpiresAt),
		videoMS(j.NextPollAt), j.LeaseOwner, videoMS(j.LeaseUntil), videoMS(j.UpdatedAt), j.JobID, j.Version)
	if err != nil {
		if isUniqueConstraintError(err) {
			return false, storage.ErrVideoUpstreamTaken
		}
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// PruneVideoJobs deletes terminal jobs last changed before cutoff, in
// bounded batches so the write lock is never held for long.
func (s *Store) PruneVideoJobs(ctx context.Context, cutoff time.Time) (int64, error) {
	const batch, maxBatches = 500, 40
	var total int64
	for i := 0; i < maxBatches; i++ {
		res, err := s.db.ExecContext(ctx, `DELETE FROM video_jobs WHERE job_id IN (SELECT job_id FROM video_jobs
			WHERE status NOT IN ('queued','in_progress') AND updated_at < ? ORDER BY updated_at LIMIT ?)`, videoMS(cutoff), batch)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		total += n
		if err != nil || n < batch {
			return total, err
		}
	}
	return total, nil
}
