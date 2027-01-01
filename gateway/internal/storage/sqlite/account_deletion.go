package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-006 §5.16 permanent account deletion. BeginAccountDeletion shuts the
// account at once; EraseDeletedAccount removes the personal data after the
// coordinator has closed the billing side. The accounts row, usage, quota and
// key-event rows stay under the account id, with nothing left that names the
// person.
const accountDeletionDDL = `
CREATE TABLE IF NOT EXISTS account_deletions (
	account_id TEXT PRIMARY KEY,
	request_id TEXT NOT NULL DEFAULT '',
	requested_at INTEGER NOT NULL,
	erased_at INTEGER NOT NULL DEFAULT 0,
	done_at INTEGER NOT NULL DEFAULT 0,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_account_deletions_due ON account_deletions(next_attempt_at) WHERE done_at = 0;
CREATE TRIGGER IF NOT EXISTS account_deletions_no_delete BEFORE DELETE ON account_deletions
BEGIN
	SELECT RAISE(ABORT, 'account_deletions are permanent');
END;
`

// The append-only guards stay, with one opening each: blanking the personal
// fields of a deleted account.
const feedbackEventsNoUpdateTriggerDDL = `CREATE TRIGGER feedback_events_no_update BEFORE UPDATE ON feedback_events
WHEN NOT (NEW.comment = '' AND NEW.event_id IS OLD.event_id AND NEW.request_id IS OLD.request_id
	AND NEW.account_id IS OLD.account_id AND NEW.scope IS OLD.scope AND NEW.rating IS OLD.rating AND NEW.created_at IS OLD.created_at
	AND EXISTS (SELECT 1 FROM account_deletions d WHERE d.account_id = OLD.account_id))
BEGIN
	SELECT RAISE(ABORT, 'feedback_events are append-only');
END`

const signupEventsNoUpdateTriggerDDL = `CREATE TRIGGER signup_events_no_update BEFORE UPDATE ON signup_events
WHEN NOT (NEW.client_ip = '' AND NEW.event_id IS OLD.event_id AND NEW.account_id IS OLD.account_id
	AND NEW.provider IS OLD.provider AND NEW.created_at IS OLD.created_at
	AND EXISTS (SELECT 1 FROM account_deletions d WHERE d.account_id = OLD.account_id))
BEGIN
	SELECT RAISE(ABORT, 'signup_events are append-only');
END`

// auditRedactSQL removes the wallet, device name and network from an audit
// payload.
const auditRedactSQL = `json_remove(payload_json, '$.payout_address', '$.wallet_fingerprint', '$.client_name', '$.start_subnet')`

// A payout binding names its account only in the payload.
const auditEventsNoUpdateTriggerDDL = `CREATE TRIGGER audit_events_no_update BEFORE UPDATE ON audit_events
WHEN NOT (json_valid(OLD.payload_json)
	AND NEW.payload_json IS json_remove(OLD.payload_json, '$.payout_address', '$.wallet_fingerprint', '$.client_name', '$.start_subnet')
	AND NEW.event_id IS OLD.event_id AND NEW.request_id IS OLD.request_id AND NEW.account_id IS OLD.account_id
	AND NEW.actor IS OLD.actor AND NEW.event_type IS OLD.event_type AND NEW.created_at IS OLD.created_at
	AND EXISTS (SELECT 1 FROM account_deletions d WHERE d.account_id = OLD.account_id
		OR (OLD.event_type = 'seller_payout_wallet_bound' AND d.account_id = json_extract(OLD.payload_json, '$.seller_account_id'))))
BEGIN
	SELECT RAISE(ABORT, 'audit_events are append-only');
END`

func (s *Store) ensureAccountDeletionTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, accountDeletionDDL); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_audit_events_account ON audit_events(account_id);
		CREATE INDEX IF NOT EXISTS idx_audit_events_seller_wallet_bound ON audit_events(event_id) WHERE event_type = 'seller_payout_wallet_bound';
		CREATE INDEX IF NOT EXISTS idx_feedback_events_account ON feedback_events(account_id);
		CREATE INDEX IF NOT EXISTS idx_signup_events_account ON signup_events(account_id);
		CREATE INDEX IF NOT EXISTS idx_email_notification_log_account ON email_notification_log(account_id);
		CREATE INDEX IF NOT EXISTS idx_support_tickets_visitor_email ON support_tickets(lower(visitor_email)) WHERE account_id = '';
	`); err != nil {
		return err
	}
	return s.replaceTriggers(ctx, []triggerDDL{
		{"feedback_events_no_update", feedbackEventsNoUpdateTriggerDDL},
		{"signup_events_no_update", signupEventsNoUpdateTriggerDDL},
		{"audit_events_no_update", auditEventsNoUpdateTriggerDDL},
	})
}

type accountStatement struct {
	sql  string
	args []any
}

func execAll(ctx context.Context, tx *immediateTx, statements []accountStatement) error {
	for _, q := range statements {
		if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}

// FindAccountsForDeletion returns the accounts an operator's query names: an
// account id, a sign-in email, or one of the wallet addresses.
func (s *Store) FindAccountsForDeletion(ctx context.Context, query string, wallets []string, limit int) ([]storage.DeletionCandidate, error) {
	q := `SELECT account_id FROM accounts WHERE account_id = ?1
		UNION SELECT account_id FROM account_identities WHERE email != '' AND email = ?1 COLLATE NOCASE`
	args := []any{query}
	for _, w := range wallets {
		q += ` UNION SELECT account_id FROM account_identities WHERE provider IN ('evm', 'solana') AND provider_user_id = ?`
		args = append(args, w)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY account_id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	ids, err := scanIDs(rows)
	if err != nil {
		return nil, err
	}
	out := make([]storage.DeletionCandidate, 0, len(ids))
	for _, id := range ids {
		var c storage.DeletionCandidate
		if c.Account, err = s.LookupAccount(ctx, id); err != nil {
			return nil, err
		}
		if c.SignIns, err = s.ListAccountIdentities(ctx, id); err != nil {
			return nil, err
		}
		if c.Deletion, err = s.LookupAccountDeletion(ctx, id); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// LookupAccountDeletion returns the deletion of the account, or nil.
func (s *Store) LookupAccountDeletion(ctx context.Context, accountID string) (*storage.AccountDeletionState, error) {
	var requested, erased, done int64
	var d storage.AccountDeletionState
	err := s.db.QueryRowContext(ctx, `
		SELECT d.requested_at, d.erased_at, d.done_at, d.last_error, d.attempts,
			COALESCE((
				SELECT json_extract(a.payload_json, '$.waived_referral_earnings')
				FROM audit_events a
				WHERE a.account_id = d.account_id
					AND a.event_type IN ('account_deletion_requested', 'account_deletion_referral_waiver')
					AND json_valid(a.payload_json)
					AND COALESCE(json_extract(a.payload_json, '$.waived_referral_earnings'), '') != ''
				ORDER BY a.rowid DESC LIMIT 1
			), '')
		FROM account_deletions d WHERE d.account_id = ?`, accountID).
		Scan(&requested, &erased, &done, &d.LastStep, &d.Attempts, &d.WaivedReferralAmount)
	d.WaivedReferrals = d.WaivedReferralAmount != ""
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d.RequestedAt = time.Unix(requested, 0).UTC()
	if erased != 0 {
		d.ErasedAt = time.Unix(erased, 0).UTC()
	}
	if done != 0 {
		d.DoneAt = time.Unix(done, 0).UTC()
	}
	return &d, nil
}

func scanIDs(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListAccountIdentities returns every sign-in of the account.
func (s *Store) ListAccountIdentities(ctx context.Context, accountID string) ([]storage.AccountIdentity, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT account_id, provider, provider_user_id, email, provider_email_verified, created_at
		FROM account_identities WHERE account_id = ? ORDER BY provider, provider_user_id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.AccountIdentity
	for rows.Next() {
		var i storage.AccountIdentity
		var emailVerified int
		var created string
		if err := rows.Scan(&i.AccountID, &i.Provider, &i.ProviderUserID, &i.Email, &emailVerified, &created); err != nil {
			return nil, err
		}
		i.ProviderEmailVerified = emailVerified != 0
		i.CreatedAt = decodeTime(created)
		out = append(out, i)
	}
	return out, rows.Err()
}

// signedOutTicketsSQL finds the tickets without an account that carry a
// verified sign-in address of the account.
const signedOutTicketsSQL = `SELECT t.ticket_id FROM support_tickets t JOIN account_identities i
	ON i.account_id = ? AND i.provider != 'instant_email' AND i.email != '' AND lower(i.email) = lower(t.visitor_email)
	WHERE t.account_id = ''`

// BeginAccountDeletion, in one transaction, blocks the account, revokes its
// keys and wallet sessions, and drops pending sign-ins and the email address.
// From its commit on no request authenticates as the account.
func (s *Store) BeginAccountDeletion(ctx context.Context, req storage.AccountDeletionRequest) error {
	now := req.Now.UTC()
	fields := map[string]string{"note": req.Note}
	if req.WaivedEarnings != "" {
		fields["waived_referral_earnings"] = req.WaivedEarnings
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists, started bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM accounts WHERE account_id = ?1),
		EXISTS (SELECT 1 FROM account_deletions WHERE account_id = ?1)`, req.AccountID).Scan(&exists, &started); err != nil {
		return err
	}
	if !exists && !req.WalletSeller {
		return storage.ErrNotFound
	}
	if started {
		return storage.ErrAccountDeletionStarted
	}
	actor := "operator"
	if req.TicketHash != "" {
		actor = req.AccountID
		if err := spendDeletionTicketTx(ctx, tx, req.TicketHash, req.AccountID, now); err != nil {
			return err
		}
	}
	id, at := req.AccountID, encodeTime(now)
	statements := []accountStatement{
		// Chats written while signed out are known by the owner's address only.
		{`DELETE FROM support_ticket_drafts WHERE ticket_id IN (` + signedOutTicketsSQL + `)`, []any{id}},
		{`DELETE FROM support_ticket_messages WHERE ticket_id IN (` + signedOutTicketsSQL + `)`, []any{id}},
		{`DELETE FROM support_tickets WHERE ticket_id IN (` + signedOutTicketsSQL + `)`, []any{id}},
		{`INSERT INTO account_deletions(account_id, request_id, requested_at) VALUES(?, ?, ?)`, []any{id, req.RequestID, now.Unix()}},
		{`UPDATE accounts SET status = 'blocked' WHERE account_id = ?`, []any{id}},
		{`INSERT INTO api_key_events(key_id, account_id, request_id, event_type, actor, created_at)
			SELECT key_id, account_id, ?, 'revoked', 'account_deletion', ? FROM api_keys WHERE account_id = ? AND status = 'active'`, []any{req.RequestID, at, id}},
		{`UPDATE api_keys SET status = 'revoked', revoked_at = ? WHERE account_id = ? AND status = 'active'`, []any{at, id}},
		{`UPDATE wallet_sessions SET status = 'revoked', revoked_at = ?, revoked_by = 'account_deletion', revoked_reason = 'account_deleted'
			WHERE account_id = ? AND status = 'active'`, []any{at, id}},
		{`DELETE FROM oauth_handoffs WHERE account_id = ?`, []any{id}},
		{`DELETE FROM device_authorizations WHERE account_id = ?`, []any{id}},
		// SPEC-006-R046: deleting an account removes its device links.
		{`UPDATE app_attest_devices SET linked_account_id = '', linked_key_id = '', linked_at = '' WHERE linked_account_id = ?`, []any{id}},
		// An instant signup is identified by its email address.
		{`UPDATE account_identities SET email = '',
			provider_user_id = CASE WHEN provider = 'instant_email' THEN 'deleted:' || rowid ELSE provider_user_id END
			WHERE account_id = ?`, []any{id}},
		{`DELETE FROM account_deletion_tickets WHERE account_id = ?`, []any{id}},
		{`DELETE FROM sign_in_hold_accounts WHERE account_id = ?`, []any{id}},
	}
	for _, hash := range req.SignInHashes {
		statements = append(statements, accountStatement{`
			INSERT INTO deleted_sign_in_holds(sign_in_hash, held_at, expires_at) VALUES(?, ?, ?)
			ON CONFLICT(sign_in_hash) DO UPDATE SET held_at = excluded.held_at, expires_at = excluded.expires_at`,
			[]any{hash, now.Unix(), now.Add(storage.SignInHoldPeriod).Unix()}})
	}
	if err := execAll(ctx, tx, statements); err != nil {
		return fmt.Errorf("begin account deletion: %w", err)
	}
	if err := insertAuditEventTx(ctx, tx, storage.AuditEvent{
		EventID: req.AuditEventID, RequestID: req.RequestID, AccountID: id, Actor: actor,
		Type: "account_deletion_requested", Payload: string(payload), CreatedAt: now,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordAccountDeletionWaiver records an operator referral-earnings waiver
// supplied on retry after BeginAccountDeletion already committed.
func (s *Store) RecordAccountDeletionWaiver(ctx context.Context, accountID, waivedAmount, requestID, auditEventID string, now time.Time) error {
	payload, err := json.Marshal(map[string]string{"waived_referral_earnings": waivedAmount})
	if err != nil {
		return err
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var started bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM account_deletions WHERE account_id = ?)`, accountID).Scan(&started); err != nil {
		return err
	}
	if !started {
		return storage.ErrNotFound
	}
	if err := insertAuditEventTx(ctx, tx, storage.AuditEvent{
		EventID: auditEventID, RequestID: requestID, AccountID: accountID, Actor: "operator",
		Type: "account_deletion_referral_waiver", Payload: string(payload), CreatedAt: now.UTC(),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// accountEraseSQL removes the account's personal data; every statement takes
// the account id. Wallet sessions reference their wallet identity, so both are
// renamed to a value that says nothing about the wallet.
var accountEraseSQL = []string{
	`DELETE FROM wallet_auth_challenges WHERE EXISTS (SELECT 1 FROM account_identities i
		WHERE i.account_id = ? AND i.provider = wallet_auth_challenges.chain AND i.provider_user_id = wallet_auth_challenges.wallet_address)`,
	`DELETE FROM wallet_session_challenges WHERE account_id = ?`,
	`UPDATE wallet_sessions SET verification_public_key = x'', session_public_key = x'',
		wallet_fingerprint = COALESCE((SELECT 'deleted:' || i.account_id || ':' || i.rowid FROM wallet_identities i
			WHERE i.wallet_namespace = wallet_sessions.wallet_namespace AND i.wallet_fingerprint = wallet_sessions.wallet_fingerprint), wallet_fingerprint)
		WHERE account_id = ?`,
	`UPDATE wallet_identities SET status = 'revoked', verification_public_key = x'',
		wallet_fingerprint = 'deleted:' || account_id || ':' || rowid
		WHERE account_id = ?`,
	`DELETE FROM api_key_labels WHERE key_id IN (SELECT key_id FROM api_keys WHERE account_id = ?)`,
	`DELETE FROM support_ticket_drafts WHERE ticket_id IN (SELECT ticket_id FROM support_tickets WHERE account_id = ?)`,
	`DELETE FROM support_ticket_messages WHERE ticket_id IN (SELECT ticket_id FROM support_tickets WHERE account_id = ?)`,
	`DELETE FROM support_tickets WHERE account_id = ?`,
	`DELETE FROM email_notification_prefs WHERE account_id = ?`,
	`DELETE FROM email_notification_log WHERE account_id = ?`,
	`UPDATE payment_email_log SET provider_message_id = '' WHERE account_id = ? AND provider_message_id != ''`,
	`DELETE FROM account_content_hash_keys WHERE account_id = ?`,
	`UPDATE feedback_events SET comment = '' WHERE comment != '' AND account_id = ?`,
	`UPDATE signup_events SET client_ip = '' WHERE client_ip != '' AND account_id = ?`,
	`DELETE FROM account_identities WHERE account_id = ?`,
}

// EraseDeletedAccount removes the personal data of an account whose deletion
// has begun. It is idempotent and does all of it every time: an operator
// repeats it after a restore.
func (s *Store) EraseDeletedAccount(ctx context.Context, accountID string, now time.Time) error {
	var started bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM account_deletions WHERE account_id = ?)`, accountID).Scan(&started); err != nil {
		return err
	}
	if !started {
		return storage.ErrNotFound
	}
	// Keep the audit lookup and batched replay IP cleanup outside the main
	// erase transaction so long-lived sessions do not hold one large write tx.
	events, err := s.personalAuditEvents(ctx, accountID)
	if err != nil {
		return fmt.Errorf("erase account: audit events: %w", err)
	}
	if err := s.eraseReplayIPs(ctx, accountID); err != nil {
		return fmt.Errorf("erase account: session addresses: %w", err)
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM account_deletions WHERE account_id = ?)`, accountID).Scan(&started); err != nil {
		return err
	}
	if !started {
		return storage.ErrNotFound
	}
	statements := []accountStatement{{`PRAGMA defer_foreign_keys = ON`, nil}}
	for _, q := range accountEraseSQL {
		statements = append(statements, accountStatement{q, []any{accountID}})
	}
	for _, id := range events {
		statements = append(statements, accountStatement{`UPDATE audit_events SET payload_json = ` + auditRedactSQL + ` WHERE event_id = ?`, []any{id}})
	}
	statements = append(statements, accountStatement{
		`UPDATE account_deletions SET erased_at = CASE erased_at WHEN 0 THEN ? ELSE erased_at END, last_error = '' WHERE account_id = ?`, []any{now.Unix(), accountID}})
	if err := execAll(ctx, tx, statements); err != nil {
		return fmt.Errorf("erase account: %w", err)
	}
	return tx.Commit()
}

// eraseReplayIPs clears the client address of the account's wallet session
// requests in small batches: there may be very many, and one update would hold
// the write lock for all of them. It walks each session along the primary key,
// so that no batch reads the rows of the ones before. The sessions are revoked
// and add no more.
func (s *Store) eraseReplayIPs(ctx context.Context, accountID string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT session_id FROM wallet_sessions WHERE account_id = ?`, accountID)
	if err != nil {
		return err
	}
	sessions, err := scanIDs(rows)
	if err != nil {
		return err
	}
	for _, session := range sessions {
		for after, more := "", true; more; {
			if after, more, err = s.eraseReplayIPBatch(ctx, session, after); err != nil {
				return err
			}
		}
	}
	return nil
}

// eraseReplayIPBatch clears the requests of one session that follow the id
// after, and returns the last one it cleared and whether others follow.
func (s *Store) eraseReplayIPBatch(ctx context.Context, session, after string) (string, bool, error) {
	const batch = 1000
	var last string
	err := s.db.QueryRowContext(ctx, `SELECT request_id FROM wallet_session_replays
		WHERE session_id = ? AND request_id > ? ORDER BY request_id LIMIT 1 OFFSET ?`, session, after, batch-1).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.db.ExecContext(ctx, `UPDATE wallet_session_replays SET metadata_client_ip = ''
			WHERE session_id = ? AND request_id > ? AND metadata_client_ip != ''`, session, after)
		return "", false, err
	}
	if err != nil {
		return "", false, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE wallet_session_replays SET metadata_client_ip = ''
		WHERE session_id = ? AND request_id > ? AND request_id <= ? AND metadata_client_ip != ''`, session, after, last)
	return last, true, err
}

// personalAuditEvents lists the account's events that auditRedactSQL changes.
func (s *Store) personalAuditEvents(ctx context.Context, accountID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT event_id FROM audit_events
		WHERE account_id = ?1
			AND CASE WHEN json_valid(payload_json)
				THEN payload_json IS NOT `+auditRedactSQL+`
				ELSE 0 END
		UNION
		SELECT event_id FROM audit_events
		WHERE event_type = 'seller_payout_wallet_bound'
			AND CASE WHEN json_valid(payload_json)
				THEN json_extract(payload_json, '$.seller_account_id') = ?1 AND payload_json IS NOT `+auditRedactSQL+`
				ELSE 0 END`, accountID)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}

// MarkAccountDeletionDone records that no step is left.
func (s *Store) MarkAccountDeletionDone(ctx context.Context, accountID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE account_deletions SET done_at = ?, last_error = '' WHERE account_id = ? AND erased_at != 0 AND done_at = 0`, now.Unix(), accountID)
	return err
}

// MarkAccountDeletionDoneIfAttempt marks the deletion complete only if no
// concurrent DeferAccountDeletion reopened it or incremented attempts.
func (s *Store) MarkAccountDeletionDoneIfAttempt(ctx context.Context, accountID string, expectedAttempts int, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE account_deletions SET done_at = ?, last_error = ''
		WHERE account_id = ? AND erased_at != 0 AND done_at = 0 AND attempts = ? AND last_error = ''`, now.Unix(), accountID, expectedAttempts)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ListClosedAccountIDs lists the deleted accounts whose billing side is closed.
// One that billing refused or has not answered for keeps its seller side.
func (s *Store) ListClosedAccountIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT account_id FROM account_deletions
		WHERE erased_at != 0 OR last_error NOT IN ('', 'billing', 'billing_blocked') ORDER BY account_id`)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}

// DueAccountDeletions lists deletions whose clean-up should run now.
func (s *Store) DueAccountDeletions(ctx context.Context, now time.Time, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT account_id FROM account_deletions
		WHERE done_at = 0 AND next_attempt_at <= ? ORDER BY next_attempt_at LIMIT ?`, now.Unix(), limit)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}

// DeferAccountDeletion records an unfinished attempt and backs off from one
// minute to six hours. It also reopens a finished deletion that an operator
// repeated after a restore.
func (s *Store) DeferAccountDeletion(ctx context.Context, accountID, reason string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE account_deletions
		SET next_attempt_at = ? + min(21600, 60 * (1 << min(attempts, 9))), attempts = attempts + 1, last_error = ?, done_at = 0
		WHERE account_id = ?`, now.Unix(), reason, accountID)
	return err
}
