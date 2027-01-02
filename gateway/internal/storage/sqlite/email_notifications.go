package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Quota-refill email storage (malibu-core#208). Every query here reads
// account metadata and aggregate token counts only; none touches request
// content.

// UpdateIdentityEmailIfEmpty stores email on the identity when its stored
// email is empty or a GitHub noreply alias (which never reaches a person). It
// never overwrites a deliverable address already on file, so a returning
// sign-in can only fill a gap. It reports whether a row changed.
func (s *Store) UpdateIdentityEmailIfEmpty(ctx context.Context, provider, providerUserID, email string) (bool, error) {
	if email == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE account_identities
		SET email = ?,
		    provider_email_verified = CASE WHEN provider = 'github' THEN 1 ELSE provider_email_verified END
		WHERE provider = ? AND provider_user_id = ?
		  AND (email = '' OR lower(email) LIKE '%@users.noreply.github.com')`, email, provider, providerUserID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// MarkGitHubIdentityEmailVerified sets provider_email_verified on a GitHub
// identity when its stored email is one of verifiedEmails, the addresses GitHub
// reports as verified for that user. The stored email never changes, and an
// address GitHub does not confirm stays unverified. It reports whether a row
// changed.
func (s *Store) MarkGitHubIdentityEmailVerified(ctx context.Context, providerUserID string, verifiedEmails []string) (bool, error) {
	args := []any{providerUserID}
	for _, email := range verifiedEmails {
		if email = strings.TrimSpace(email); email != "" {
			args = append(args, email)
		}
	}
	if len(args) == 1 {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE account_identities SET provider_email_verified = 1
		WHERE provider = 'github' AND provider_user_id = ? AND provider_email_verified = 0
		  AND email COLLATE NOCASE IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)-1), ",")+`)`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// UpdateIdentityProviderCreatedAtIfEmpty stores the OAuth provider account
// creation timestamp (UTC RFC3339) when not yet recorded. Existing rows stay
// unchanged so a timestamp is never overwritten.
func (s *Store) UpdateIdentityProviderCreatedAtIfEmpty(ctx context.Context, provider, providerUserID string, createdAt time.Time) (bool, error) {
	if createdAt.IsZero() {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE account_identities SET provider_created_at_utc = ?
		WHERE provider = ? AND provider_user_id = ?
		  AND (provider_created_at_utc IS NULL OR provider_created_at_utc = '')`,
		encodeTime(createdAt.UTC()), provider, providerUserID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// QuotaRefillCandidates returns the accounts eligible for the quota-refill
// email on q.DayUTC. An account qualifies only if all of these hold:
//
//   - it has a GitHub or Google identity with a non-empty, non-noreply email
//     (instant email, wallet and keyless prepaid accounts have no OAuth identity
//     and are excluded by the id prefixes too);
//   - accounts.status is active and quota_class is default (prepaid-only,
//     wholesale and other special classes are skipped);
//   - quota-refill mail is not turned off;
//   - its free-quota usage on q.YesterdayUTC (usage_events not funded by an
//     allowance, the same sum as the daily quota) is at least
//     q.MinTokensUsedYesterday;
//   - it shows no paid funding: no prepaid, instant_funded or recent
//     allowance marker, and no allowance-funded reservation since
//     q.PaidLookbackUTC (the caller also asks the coordinator);
//   - its unengaged-send count is below q.MaxConsecutiveUnengaged, where the
//     count resets once the account used the API on or after its last send day.
//     With the usage rule above this is defense in depth: an account that used
//     min tokens yesterday has always used the API since any earlier send, so
//     the count only binds if that rule is relaxed;
//   - it has no log row for the template on q.DayUTC.
func (s *Store) QuotaRefillCandidates(ctx context.Context, q storage.QuotaRefillQuery) ([]storage.QuotaRefillCandidate, error) {
	if q.DayUTC == "" || q.YesterdayUTC == "" || q.PaidLookbackUTC == "" || q.MinTokensUsedYesterday <= 0 || q.MaxConsecutiveUnengaged <= 0 {
		return nil, fmt.Errorf("quota refill query incomplete")
	}
	limit := q.Limit
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT account_id, email, used, effective_unengaged FROM (
			SELECT gh.account_id AS account_id, gh.email AS email,
				(SELECT COALESCE(SUM(u.total_tokens), 0)
				   FROM usage_events u
				  WHERE u.account_id = gh.account_id AND u.window_date = ?
				    AND NOT EXISTS (
				        SELECT 1 FROM quota_reservations qr
				         WHERE qr.account_id = u.account_id
				           AND qr.request_id = u.request_id
				           AND qr.funding_source = 'allowance')) AS used,
				CASE
					WHEN COALESCE(p.consecutive_unengaged, 0) = 0 THEN 0
					WHEN EXISTS (
						SELECT 1 FROM usage_events u2
						 WHERE u2.account_id = gh.account_id
						   AND u2.window_date >= (
						       SELECT MAX(l2.day_utc) FROM email_notification_log l2
						        WHERE l2.account_id = gh.account_id AND l2.template = ? AND l2.status = 'sent'))
					THEN 0
					ELSE p.consecutive_unengaged
				END AS effective_unengaged
			FROM (
				SELECT i.account_id AS account_id, MIN(i.email) AS email
				  FROM account_identities i
				 WHERE i.provider IN ('github', 'google', 'apple', 'email')
				   AND i.email <> ''
				   AND lower(i.email) NOT LIKE '%@users.noreply.github.com'
				   AND lower(i.email) NOT LIKE '%@privaterelay.appleid.com'
				   AND lower(i.email) NOT LIKE '%.privaterelay.appleid.com'
				   AND lower(rtrim(i.email, '.')) NOT LIKE '%@privaterelay.appleid.com'
				   AND lower(rtrim(i.email, '.')) NOT LIKE '%.privaterelay.appleid.com'
				 GROUP BY i.account_id
			) gh
			JOIN accounts a ON a.account_id = gh.account_id
			LEFT JOIN email_notification_prefs p ON p.account_id = gh.account_id
			WHERE gh.account_id > ?
			  AND a.status = 'active'
			  AND a.quota_class = 'default'
			  AND substr(gh.account_id, 1, 10) <> 'acct_inst_'
			  AND substr(gh.account_id, 1, 8) <> 'prepaid_'
			  AND COALESCE(p.quota_refill_enabled, 1) = 1
			  AND NOT EXISTS (
			      SELECT 1 FROM allowance_active_days d
			       WHERE d.account_id = gh.account_id
			         AND (d.day IN ('prepaid', 'instant_funded') OR d.day >= ?))
			  AND NOT EXISTS (
			      SELECT 1 FROM quota_reservations qa
			       WHERE qa.account_id = gh.account_id
			         AND qa.funding_source = 'allowance'
			         AND qa.window_date >= ?)
			  AND NOT EXISTS (
			      SELECT 1 FROM email_notification_log l
			       WHERE l.account_id = gh.account_id AND l.template = ? AND l.day_utc = ?)
		)
		WHERE used >= ? AND effective_unengaged < ?
		ORDER BY account_id
		LIMIT ?`,
		q.YesterdayUTC,
		storage.EmailTemplateQuotaRefill,
		q.AfterAccountID,
		q.YesterdayUTC,
		q.PaidLookbackUTC,
		storage.EmailTemplateQuotaRefill, q.DayUTC,
		q.MinTokensUsedYesterday, q.MaxConsecutiveUnengaged,
		limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.QuotaRefillCandidate
	for rows.Next() {
		var c storage.QuotaRefillCandidate
		if err := rows.Scan(&c.AccountID, &c.Email, &c.TokensUsedYesterday, &c.ConsecutiveUnengaged); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ClaimEmailNotification takes the daily send lock for (account, template,
// day) by inserting its log row with status failed; FinishEmailNotification
// later records the outcome. It reports false, and sends must not happen,
// when the row already exists: a restart, retry or second gateway color
// already claimed that day.
func (s *Store) ClaimEmailNotification(ctx context.Context, accountID, template, dayUTC string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO email_notification_log(account_id, template, day_utc, status, created_at)
		VALUES(?, ?, ?, 'failed', ?)
		ON CONFLICT(account_id, template, day_utc) DO NOTHING`,
		accountID, template, dayUTC, encodeTime(now.UTC()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ClaimEmailNotificationOnceSince is ClaimEmailNotification for an email that
// goes out at most once per period: in the same statement it also reports false
// when the account has any row of the template dayUTC on or after sinceDayUTC.
func (s *Store) ClaimEmailNotificationOnceSince(ctx context.Context, accountID, template, dayUTC, sinceDayUTC string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO email_notification_log(account_id, template, day_utc, status, created_at)
		SELECT ?1, ?2, ?3, 'failed', ?4
		 WHERE NOT EXISTS (
		       SELECT 1 FROM email_notification_log
		        WHERE account_id = ?1 AND template = ?2 AND day_utc >= ?5)
		ON CONFLICT(account_id, template, day_utc) DO NOTHING`,
		accountID, template, dayUTC, encodeTime(now.UTC()), sinceDayUTC)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FinishEmailNotification records the outcome of a claimed send. A sent
// quota-refill email also advances the account's unengaged-send count (reset
// first if the account used the API on or after its previous send day) in
// the same transaction.
func (s *Store) FinishEmailNotification(ctx context.Context, accountID, template, dayUTC, status, providerMessageID string, now time.Time) error {
	switch status {
	case storage.EmailStatusSent, storage.EmailStatusFailed, storage.EmailStatusSkipped:
	default:
		return fmt.Errorf("unknown email notification status %q", status)
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if status == storage.EmailStatusSent && template == storage.EmailTemplateQuotaRefill {
		var prevDay sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT MAX(day_utc) FROM email_notification_log
			 WHERE account_id = ? AND template = ? AND status = 'sent' AND day_utc < ?`,
			accountID, template, dayUTC).Scan(&prevDay); err != nil {
			return err
		}
		engaged := false
		if prevDay.Valid && prevDay.String != "" {
			var one int
			err := tx.QueryRowContext(ctx, `
				SELECT 1 FROM usage_events WHERE account_id = ? AND window_date >= ? LIMIT 1`,
				accountID, prevDay.String).Scan(&one)
			switch {
			case err == nil:
				engaged = true
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		ts := encodeTime(now.UTC())
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO email_notification_prefs(account_id, quota_refill_enabled, consecutive_unengaged, updated_at)
			VALUES(?, 1, 1, ?)
			ON CONFLICT(account_id) DO UPDATE SET
				consecutive_unengaged = CASE WHEN ? THEN 1 ELSE email_notification_prefs.consecutive_unengaged + 1 END,
				updated_at = excluded.updated_at`,
			accountID, ts, engaged); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE email_notification_log SET status = ?, provider_message_id = ?
		 WHERE account_id = ? AND template = ? AND day_utc = ?`,
		status, providerMessageID, accountID, template, dayUTC)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrNotFound
	}
	return tx.Commit()
}

// ReleaseEmailNotificationClaim deletes an un-sent claim row (status='failed'
// and empty provider_message_id) so a transient pre-send failure such as a
// primary eligibility read error or pre-send sleep cancellation can be retried
// on the next poll. Never deletes a 'sent' row or any row carrying a provider id.
func (s *Store) ReleaseEmailNotificationClaim(ctx context.Context, accountID, template, dayUTC string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM email_notification_log
		 WHERE account_id = ? AND template = ? AND day_utc = ?
		   AND status = 'failed' AND provider_message_id = ''`,
		accountID, template, dayUTC)
	return err
}

// CountEmailNotificationAttempts counts the send attempts for template on
// dayUTC: log rows with status sent or failed. A row claimed for a send still
// in flight reads as failed, so it counts too; rows skipped before any send
// do not.
func (s *Store) CountEmailNotificationAttempts(ctx context.Context, template, dayUTC string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM email_notification_log
		 WHERE day_utc = ? AND template = ? AND status IN ('sent', 'failed')`,
		dayUTC, template).Scan(&n)
	return n, err
}

// CountEmailNotificationAttemptsCreatedOnDay counts send attempts for
// template whose claim/send timestamp (created_at, UTC RFC3339Nano) falls
// on sendDayUTC (YYYY-MM-DD), regardless of the idempotency day_utc bucket.
func (s *Store) CountEmailNotificationAttemptsCreatedOnDay(ctx context.Context, template, sendDayUTC string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM email_notification_log
		 WHERE template = ? AND status IN ('sent', 'failed')
		   AND substr(created_at, 1, 10) = ?`,
		template, sendDayUTC).Scan(&n)
	return n, err
}

// EmailNotificationCounts returns log row counts grouped by day, template and
// status for days on or after fromDayUTC, newest day first. Read-only and
// aggregate: it selects no account id, address or provider message id.
func (s *Store) EmailNotificationCounts(ctx context.Context, fromDayUTC string) ([]storage.EmailNotificationCount, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT day_utc, template, status, COUNT(*) FROM email_notification_log
		 WHERE day_utc >= ?
		 GROUP BY day_utc, template, status
		 ORDER BY day_utc DESC, template, status`, fromDayUTC)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.EmailNotificationCount
	for rows.Next() {
		var c storage.EmailNotificationCount
		if err := rows.Scan(&c.DayUTC, &c.Template, &c.Status, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PruneEmailNotificationLog deletes log rows for days before beforeDayUTC.
func (s *Store) PruneEmailNotificationLog(ctx context.Context, beforeDayUTC string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM email_notification_log WHERE day_utc < ?`, beforeDayUTC)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetEmailNotificationPrefs returns the account's mail settings, or the
// defaults (enabled) when none are stored.
func (s *Store) GetEmailNotificationPrefs(ctx context.Context, accountID string) (storage.EmailNotificationPrefs, error) {
	prefs := storage.EmailNotificationPrefs{AccountID: accountID, QuotaRefillEnabled: true}
	var enabled int
	var unsubscribedAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT quota_refill_enabled, unsubscribed_at, consecutive_unengaged, updated_at
		  FROM email_notification_prefs WHERE account_id = ?`, accountID).
		Scan(&enabled, &unsubscribedAt, &prefs.ConsecutiveUnengaged, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return prefs, nil
	}
	if err != nil {
		return storage.EmailNotificationPrefs{}, err
	}
	prefs.QuotaRefillEnabled = enabled != 0
	if unsubscribedAt != "" {
		prefs.UnsubscribedAt = decodeTime(unsubscribedAt)
	}
	prefs.UpdatedAt = decodeTime(updatedAt)
	return prefs, nil
}

// SetQuotaRefillEnabled turns quota-refill mail on or off for the account.
// Turning it off stamps unsubscribed_at (kept on repeat calls, so the first
// unsubscribe time survives); turning it on clears the stamp and the
// unengaged-send count.
func (s *Store) SetQuotaRefillEnabled(ctx context.Context, accountID string, enabled bool, now time.Time) error {
	ts := encodeTime(now.UTC())
	if enabled {
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO email_notification_prefs(account_id, quota_refill_enabled, unsubscribed_at, consecutive_unengaged, updated_at)
			VALUES(?, 1, '', 0, ?)
			ON CONFLICT(account_id) DO UPDATE SET
				quota_refill_enabled = 1, unsubscribed_at = '', consecutive_unengaged = 0, updated_at = excluded.updated_at`,
			accountID, ts)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO email_notification_prefs(account_id, quota_refill_enabled, unsubscribed_at, updated_at)
		VALUES(?, 0, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET
			quota_refill_enabled = 0,
			unsubscribed_at = CASE WHEN email_notification_prefs.unsubscribed_at = '' THEN excluded.unsubscribed_at ELSE email_notification_prefs.unsubscribed_at END,
			updated_at = excluded.updated_at`,
		accountID, ts, ts)
	return err
}

// QuotaRefillStillEligible re-reads, on the primary, the fast-changing rules
// for one claimed account right before its send: the account is still active
// and quota-refill mail is still on.
func (s *Store) QuotaRefillStillEligible(ctx context.Context, accountID string) (bool, error) {
	var ok int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM accounts a
		LEFT JOIN email_notification_prefs p ON p.account_id = a.account_id
		WHERE a.account_id = ? AND a.status = 'active' AND a.quota_class = 'default'
		  AND COALESCE(p.quota_refill_enabled, 1) = 1`, accountID).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// paymentEmailClaimStaleAfter is how long an in-flight 'claimed' row waits
// before another poll may re-claim it (up to paymentEmailMaxAttempts total).
const (
	paymentEmailClaimStaleAfter = 10 * time.Minute
	paymentEmailMaxAttempts     = 3
)

// ClaimPaymentEmail takes the per-payment send lock for (eventID, template) by
// inserting status='claimed' (attempts=1), or atomically re-claiming a stale
// 'claimed' row older than paymentEmailClaimStaleAfter with empty
// provider_message_id and attempts < paymentEmailMaxAttempts.
func (s *Store) ClaimPaymentEmail(ctx context.Context, eventID, template, accountID, dayUTC string, now time.Time) (bool, error) {
	nowUTC := now.UTC()
	staleBefore := encodeTime(nowUTC.Add(-paymentEmailClaimStaleAfter))
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO payment_email_log(event_id, template, account_id, day_utc, status, attempts, created_at)
		VALUES(?, ?, ?, ?, 'claimed', 1, ?)
		ON CONFLICT(event_id, template) DO UPDATE SET
			status = 'claimed',
			attempts = payment_email_log.attempts + 1,
			created_at = excluded.created_at
		WHERE payment_email_log.status = 'claimed'
		  AND payment_email_log.provider_message_id = ''
		  AND payment_email_log.attempts < ?
		  AND payment_email_log.created_at <= ?`,
		eventID, template, accountID, dayUTC, encodeTime(nowUTC), paymentEmailMaxAttempts, staleBefore)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FinishPaymentEmail records the terminal outcome of a claimed payment email.
func (s *Store) FinishPaymentEmail(ctx context.Context, eventID, template, status, providerMessageID string, _ time.Time) error {
	switch status {
	case storage.EmailStatusSent, storage.EmailStatusFailed, storage.EmailStatusSkipped:
	default:
		return fmt.Errorf("unknown payment email status %q", status)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE payment_email_log SET status = ?, provider_message_id = ?
		 WHERE event_id = ? AND template = ?`,
		status, providerMessageID, eventID, template)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrNotFound
	}
	return nil
}

// HasPaymentEmail reports whether a handled, exhausted, or fresh in-flight
// claim row already exists for (eventID, template) relative to now.
func (s *Store) HasPaymentEmail(ctx context.Context, eventID, template string, now time.Time) (bool, error) {
	staleBefore := encodeTime(now.UTC().Add(-paymentEmailClaimStaleAfter))
	var one int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM payment_email_log
		 WHERE event_id = ? AND template = ?
		   AND (status IN ('sent', 'failed', 'skipped') OR (status = 'claimed' AND (attempts >= ? OR created_at > ?)))
		 LIMIT 1`,
		eventID, template, paymentEmailMaxAttempts, staleBefore).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// PaymentEmailSent reports whether the email for (eventID, template) was sent.
func (s *Store) PaymentEmailSent(ctx context.Context, eventID, template string) (bool, error) {
	var sent bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM payment_email_log WHERE event_id = ? AND template = ? AND status = 'sent')`, eventID, template).Scan(&sent)
	return sent, err
}

// ReleasePaymentEmailClaim deletes an un-sent in-flight claim row
// (status = 'claimed' and empty provider_message_id) so a retryable error can
// be retried on the next poll. Terminal 'failed', 'sent', and 'skipped' rows
// are never deleted.
func (s *Store) ReleasePaymentEmailClaim(ctx context.Context, eventID, template string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM payment_email_log
		 WHERE event_id = ? AND template = ?
		   AND status = 'claimed' AND provider_message_id = ''`,
		eventID, template)
	return err
}

// PaymentEmailCounts returns aggregate payment_email_log row counts grouped by
// day, template, and status for days on or after fromDayUTC.
func (s *Store) PaymentEmailCounts(ctx context.Context, fromDayUTC string) ([]storage.EmailNotificationCount, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT day_utc, template, status, COUNT(*) FROM payment_email_log
		 WHERE day_utc >= ?
		 GROUP BY day_utc, template, status
		 ORDER BY day_utc DESC, template, status`, fromDayUTC)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.EmailNotificationCount
	for rows.Next() {
		var c storage.EmailNotificationCount
		if err := rows.Scan(&c.DayUTC, &c.Template, &c.Status, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
