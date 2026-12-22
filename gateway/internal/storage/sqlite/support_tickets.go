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

const (
	// supportMaxListLimit leaves room for the admin list's one-row lookahead.
	supportMaxListLimit      = 500
	supportMaxThreadMessages = 1000
	supportTimeLayout        = "2006-01-02T15:04:05.000000000Z"
	supportMaxPendingDrafts  = 20
	supportMaxListedDrafts   = 100
	supportMaxAgentNotes     = 100
)

var (
	validSupportStatuses     = map[string]bool{"open": true, "waiting_on_user": true, "escalated": true, "resolved": true, "closed": true}
	validSupportPriorities   = map[string]bool{"low": true, "normal": true, "high": true, "urgent": true}
	validSupportHandlerModes = map[string]bool{"agent_auto": true, "agent_copilot": true, "human_only": true}
	validSupportCategories   = map[string]bool{"billing": true, "plans": true, "api_error": true, "account_keys": true, "general": true, "other": true}
)

func encodeSupportTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(supportTimeLayout)
}

func decodeSupportTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return decodeTime(raw)
	}
	return t.UTC()
}

func clampSupportLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > supportMaxListLimit {
		return supportMaxListLimit
	}
	return limit
}

type supportRowScanner interface {
	Scan(dest ...any) error
}

func scanSupportTicket(row supportRowScanner) (storage.SupportTicket, error) {
	var t storage.SupportTicket
	var lastUser, createdAt, updatedAt, closedAt string
	err := row.Scan(
		&t.TicketID,
		&t.AccountID,
		&t.VisitorTokenHash,
		&t.VisitorEmail,
		&t.Channel,
		&t.Category,
		&t.Subject,
		&t.Status,
		&t.Priority,
		&t.HandlerMode,
		&t.AttachedRequestID,
		&t.SourcePage,
		&lastUser,
		&createdAt,
		&updatedAt,
		&closedAt,
	)
	if err != nil {
		return storage.SupportTicket{}, err
	}
	t.LastUserActivity = decodeSupportTime(lastUser)
	t.CreatedAt = decodeSupportTime(createdAt)
	t.UpdatedAt = decodeSupportTime(updatedAt)
	t.ClosedAt = decodeSupportTime(closedAt)
	return t, nil
}

func scanSupportTicketSummary(row supportRowScanner) (storage.SupportTicketSummary, error) {
	var s storage.SupportTicketSummary
	var createdAt, updatedAt, closedAt string
	err := row.Scan(
		&s.TicketID,
		&s.AccountID,
		&s.VisitorEmail,
		&s.Channel,
		&s.Category,
		&s.Subject,
		&s.Status,
		&s.Priority,
		&s.HandlerMode,
		&s.AttachedRequestID,
		&s.SourcePage,
		&s.MessageCount,
		&s.LastSenderRole,
		&createdAt,
		&updatedAt,
		&closedAt,
	)
	if err != nil {
		return storage.SupportTicketSummary{}, err
	}
	s.CreatedAt = decodeSupportTime(createdAt)
	s.UpdatedAt = decodeSupportTime(updatedAt)
	s.ClosedAt = decodeSupportTime(closedAt)
	return s, nil
}

func scanSupportMessages(rows *sql.Rows) ([]storage.SupportTicketMessage, error) {
	defer rows.Close()
	out := make([]storage.SupportTicketMessage, 0, 8)
	for rows.Next() {
		var m storage.SupportTicketMessage
		var internalInt int
		var createdAt string
		if err := rows.Scan(&m.MessageID, &m.TicketID, &m.SenderRole, &m.SenderLabel, &m.Body, &internalInt, &createdAt); err != nil {
			return nil, err
		}
		m.IsInternalNote = internalInt != 0
		m.CreatedAt = decodeSupportTime(createdAt)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const supportTicketColumns = `ticket_id, account_id, visitor_token_hash, visitor_email, channel, category, subject, status, priority, handler_mode, attached_request_id, source_page, last_user_activity_at, created_at, updated_at, closed_at`

func (s *Store) CreateSupportTicket(ctx context.Context, ticket storage.SupportTicket, firstMsg storage.SupportTicketMessage, maxOpenPerAccount int, visitor storage.SupportVisitorLimits) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if ticket.AccountID == "" {
		if err := checkVisitorCapacityTx(ctx, tx, visitor); err != nil {
			return err
		}
	}

	if maxOpenPerAccount > 0 && ticket.AccountID != "" {
		var openCount int
		err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM support_tickets
			WHERE account_id = ? AND status IN ('open', 'waiting_on_user', 'escalated')
		`, ticket.AccountID).Scan(&openCount)
		if err != nil {
			return err
		}
		if openCount >= maxOpenPerAccount {
			return storage.ErrSupportOpenLimitReached
		}
	}

	if ticket.Priority == "" {
		ticket.Priority = "normal"
	}
	if ticket.HandlerMode == "" {
		ticket.HandlerMode = "agent_copilot"
	}
	if ticket.Status == "" {
		ticket.Status = "open"
	}
	if ticket.Channel != "web_chat" && ticket.Channel != "console_chat" && ticket.Channel != "console_ticket" && ticket.Channel != "email" {
		return errors.New("invalid support ticket channel")
	}
	if !validSupportCategories[ticket.Category] || !validSupportStatuses[ticket.Status] ||
		!validSupportPriorities[ticket.Priority] || !validSupportHandlerModes[ticket.HandlerMode] {
		return errors.New("invalid support ticket field")
	}
	if ticket.Status != "open" && ticket.Status != "waiting_on_user" && ticket.Status != "escalated" {
		return errors.New("new support ticket must start in an active status")
	}
	firstMsg.TicketID = ticket.TicketID
	firstMsg.SenderRole = "user"
	firstMsg.IsInternalNote = false
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO support_tickets (`+supportTicketColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		ticket.TicketID,
		ticket.AccountID,
		ticket.VisitorTokenHash,
		ticket.VisitorEmail,
		ticket.Channel,
		ticket.Category,
		ticket.Subject,
		ticket.Status,
		ticket.Priority,
		ticket.HandlerMode,
		ticket.AttachedRequestID,
		ticket.SourcePage,
		encodeSupportTime(ticket.LastUserActivity),
		encodeSupportTime(ticket.CreatedAt),
		encodeSupportTime(ticket.UpdatedAt),
		encodeSupportTime(ticket.ClosedAt),
	); err != nil {
		return err
	}

	internalInt := 0
	if firstMsg.IsInternalNote {
		internalInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO support_ticket_messages (message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`,
		firstMsg.MessageID,
		ticket.TicketID,
		firstMsg.SenderRole,
		firstMsg.SenderLabel,
		firstMsg.Body,
		internalInt,
		encodeSupportTime(firstMsg.CreatedAt),
	); err != nil {
		return err
	}

	return tx.Commit()
}

// checkVisitorCapacityTx enforces the global cap on active unclaimed visitor
// tickets inside the caller's write transaction.
func checkVisitorCapacityTx(ctx context.Context, tx *immediateTx, visitor storage.SupportVisitorLimits) error {
	if visitor.MaxOpenVisitorTickets <= 0 {
		return nil
	}
	var n int
	if err := tx.QueryRowContext(ctx, activeVisitorCountSQL, encodeSupportTime(visitor.ActiveSince)).Scan(&n); err != nil {
		return err
	}
	if n >= visitor.MaxOpenVisitorTickets {
		return storage.ErrSupportVisitorCapacity
	}
	return nil
}

// activeVisitorCountSQL counts active unclaimed visitor tickets created at
// or after ? (the empty string counts all of them).
const activeVisitorCountSQL = `
	SELECT COUNT(*) FROM support_tickets
	WHERE account_id = '' AND status IN ('open', 'waiting_on_user', 'escalated') AND created_at >= ?`

// CountActiveVisitorSupportTickets is the read-side pre-check for the
// visitor cap; the write transaction re-checks it.
func (s *Store) CountActiveVisitorSupportTickets(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, activeVisitorCountSQL, encodeSupportTime(since)).Scan(&n)
	return n, err
}

func (s *Store) ListSupportTicketsByAccount(ctx context.Context, accountID, statusFilter string, limit int) ([]storage.SupportTicketSummary, error) {
	if accountID == "" {
		return []storage.SupportTicketSummary{}, nil
	}
	limit = clampSupportLimit(limit)
	var args []any
	where := `WHERE t.account_id = ?`
	args = append(args, accountID)
	switch statusFilter {
	case "active":
		where += ` AND t.status IN ('open', 'waiting_on_user', 'escalated')`
	case "resolved":
		where += ` AND t.status IN ('resolved', 'closed')`
	case "open", "waiting_on_user", "escalated", "closed":
		where += ` AND t.status = ?`
		args = append(args, statusFilter)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			t.ticket_id, t.account_id, t.visitor_email, t.channel, t.category, t.subject,
			t.status, t.priority, t.handler_mode, t.attached_request_id, t.source_page,
			(SELECT COUNT(*) FROM support_ticket_messages m WHERE m.ticket_id = t.ticket_id AND m.is_internal_note = 0) AS message_count,
			COALESCE((SELECT m2.sender_role FROM support_ticket_messages m2 WHERE m2.ticket_id = t.ticket_id AND m2.is_internal_note = 0 ORDER BY m2.created_at DESC, m2.message_id DESC LIMIT 1), '') AS last_sender_role,
			t.created_at, t.updated_at, t.closed_at
		FROM support_tickets t
		`+where+`
		ORDER BY t.updated_at DESC, t.ticket_id DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]storage.SupportTicketSummary, 0, 16)
	for rows.Next() {
		item, err := scanSupportTicketSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) GetSupportTicketByAccount(ctx context.Context, ticketID, accountID string) (storage.SupportTicket, []storage.SupportTicketMessage, error) {
	if ticketID == "" || accountID == "" {
		return storage.SupportTicket{}, nil, storage.ErrNotFound
	}
	ticket, err := scanSupportTicket(s.db.QueryRowContext(ctx, `
		SELECT `+supportTicketColumns+`
		FROM support_tickets
		WHERE ticket_id = ? AND account_id = ?
	`, ticketID, accountID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportTicket{}, nil, storage.ErrNotFound
		}
		return storage.SupportTicket{}, nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at
		FROM support_ticket_messages
		WHERE ticket_id = ? AND is_internal_note = 0
		ORDER BY created_at ASC, message_id ASC
	`, ticketID)
	if err != nil {
		return storage.SupportTicket{}, nil, err
	}
	msgs, err := scanSupportMessages(rows)
	if err != nil {
		return storage.SupportTicket{}, nil, err
	}
	return ticket, msgs, nil
}

func (s *Store) GetSupportTicketByVisitorHash(ctx context.Context, ticketID, visitorTokenHash string) (storage.SupportTicket, []storage.SupportTicketMessage, error) {
	if ticketID == "" || visitorTokenHash == "" {
		return storage.SupportTicket{}, nil, storage.ErrNotFound
	}
	ticket, err := scanSupportTicket(s.db.QueryRowContext(ctx, `
		SELECT `+supportTicketColumns+`
		FROM support_tickets
		WHERE ticket_id = ? AND visitor_token_hash = ? AND visitor_token_hash != '' AND account_id = ''
	`, ticketID, visitorTokenHash))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportTicket{}, nil, storage.ErrNotFound
		}
		return storage.SupportTicket{}, nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at
		FROM support_ticket_messages
		WHERE ticket_id = ? AND is_internal_note = 0
		ORDER BY created_at ASC, message_id ASC
	`, ticketID)
	if err != nil {
		return storage.SupportTicket{}, nil, err
	}
	msgs, err := scanSupportMessages(rows)
	if err != nil {
		return storage.SupportTicket{}, nil, err
	}
	return ticket, msgs, nil
}

func (s *Store) AppendSupportUserMessage(ctx context.Context, p storage.SupportUserMessageParams) (storage.SupportTicket, storage.SupportTicketMessage, error) {
	if p.TicketID == "" || (p.AccountID == "" && p.VisitorTokenHash == "") {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, storage.ErrNotFound
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
	}
	defer tx.Rollback()

	var row *sql.Row
	if p.AccountID != "" {
		row = tx.QueryRowContext(ctx, `
			SELECT `+supportTicketColumns+`
			FROM support_tickets
			WHERE ticket_id = ? AND account_id = ?
		`, p.TicketID, p.AccountID)
	} else {
		row = tx.QueryRowContext(ctx, `
			SELECT `+supportTicketColumns+`
			FROM support_tickets
			WHERE ticket_id = ? AND visitor_token_hash = ? AND visitor_token_hash != '' AND account_id = ''
		`, p.TicketID, p.VisitorTokenHash)
	}
	ticket, err := scanSupportTicket(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportTicket{}, storage.SupportTicketMessage{}, storage.ErrNotFound
		}
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
	}
	if ticket.Status == "closed" {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, storage.ErrSupportTicketClosed
	}

	// Always enforce the hard per-thread total-message cap even if a caller
	// leaves MaxUserMessages unset.
	var totalMsgs int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id = ?`, ticket.TicketID).Scan(&totalMsgs); err != nil {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
	}
	if totalMsgs >= supportMaxThreadMessages {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, storage.ErrSupportMessageLimitReached
	}
	if p.MaxUserMessages > 0 {
		var userCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM support_ticket_messages
			WHERE ticket_id = ? AND sender_role = 'user' AND is_internal_note = 0
		`, p.TicketID).Scan(&userCount); err != nil {
			return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
		}
		if userCount >= p.MaxUserMessages {
			return storage.SupportTicket{}, storage.SupportTicketMessage{}, storage.ErrSupportMessageLimitReached
		}
	}

	nextStatus := ticket.Status
	if ticket.Status == "waiting_on_user" || ticket.Status == "resolved" {
		// Account open-ticket cap runs before inserting the new message row.
		// Anonymous visitor creation/reopen rate limits are enforced at the
		// router layer via per-IP/subnet durable caps and MaxUserMessages.
		if ticket.Status == "resolved" && p.MaxOpenPerAccount > 0 && ticket.AccountID != "" {
			var openCount int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM support_tickets
				WHERE account_id = ? AND status IN ('open', 'waiting_on_user', 'escalated')
			`, ticket.AccountID).Scan(&openCount); err != nil {
				return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
			}
			if openCount >= p.MaxOpenPerAccount {
				return storage.SupportTicket{}, storage.SupportTicketMessage{}, storage.ErrSupportOpenLimitReached
			}
		}
		if ticket.Status == "resolved" && ticket.AccountID == "" {
			if err := checkVisitorCapacityTx(ctx, tx, p.VisitorLimits); err != nil {
				return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
			}
		}
		nextStatus = "open"
	}

	msg := p.Message
	msg.TicketID = ticket.TicketID
	msg.SenderRole = "user"
	msg.IsInternalNote = false
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = p.Now.UTC()
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO support_ticket_messages (message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at)
		VALUES (?, ?, 'user', ?, ?, 0, ?)
	`, msg.MessageID, msg.TicketID, msg.SenderLabel, msg.Body, encodeSupportTime(msg.CreatedAt)); err != nil {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
	}
	nextEmail := ticket.VisitorEmail
	if p.VisitorEmail != "" && ticket.AccountID == "" {
		nextEmail = p.VisitorEmail
	}
	nowUTC := p.Now.UTC()
	if _, err := tx.ExecContext(ctx, `
		UPDATE support_tickets
		SET status = ?, visitor_email = ?, last_user_activity_at = ?, updated_at = ?
		WHERE ticket_id = ?
	`, nextStatus, nextEmail, encodeSupportTime(nowUTC), encodeSupportTime(nowUTC), ticket.TicketID); err != nil {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
	}

	ticket.Status = nextStatus
	ticket.VisitorEmail = nextEmail
	ticket.LastUserActivity = nowUTC
	ticket.UpdatedAt = nowUTC

	if err := tx.Commit(); err != nil {
		return storage.SupportTicket{}, storage.SupportTicketMessage{}, err
	}
	return ticket, msg, nil
}

func (s *Store) CloseSupportTicket(ctx context.Context, ticketID, accountID, visitorTokenHash string, now time.Time) (storage.SupportTicket, bool, error) {
	if ticketID == "" || (accountID == "" && visitorTokenHash == "") {
		return storage.SupportTicket{}, false, storage.ErrNotFound
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.SupportTicket{}, false, err
	}
	defer tx.Rollback()

	var row *sql.Row
	if accountID != "" {
		row = tx.QueryRowContext(ctx, `
			SELECT `+supportTicketColumns+`
			FROM support_tickets
			WHERE ticket_id = ? AND account_id = ?
		`, ticketID, accountID)
	} else {
		row = tx.QueryRowContext(ctx, `
			SELECT `+supportTicketColumns+`
			FROM support_tickets
			WHERE ticket_id = ? AND visitor_token_hash = ? AND visitor_token_hash != '' AND account_id = ''
		`, ticketID, visitorTokenHash)
	}
	ticket, err := scanSupportTicket(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportTicket{}, false, storage.ErrNotFound
		}
		return storage.SupportTicket{}, false, err
	}
	changed := false
	nowUTC := now.UTC()
	if ticket.Status != "closed" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE support_tickets
			SET status = 'closed', closed_at = ?, updated_at = ?
			WHERE ticket_id = ?
		`, encodeSupportTime(nowUTC), encodeSupportTime(nowUTC), ticket.TicketID); err != nil {
			return storage.SupportTicket{}, false, err
		}
		ticket.Status = "closed"
		ticket.ClosedAt = nowUTC
		ticket.UpdatedAt = nowUTC
		changed = true
	}
	if err := tx.Commit(); err != nil {
		return storage.SupportTicket{}, false, err
	}
	return ticket, changed, nil
}

func (s *Store) ClaimVisitorSupportTicket(ctx context.Context, ticketID, visitorTokenHash, accountID string, maxOpenPerAccount int, now time.Time) (storage.SupportTicket, bool, error) {
	if ticketID == "" || visitorTokenHash == "" || accountID == "" {
		return storage.SupportTicket{}, false, storage.ErrNotFound
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.SupportTicket{}, false, err
	}
	defer tx.Rollback()

	ticket, err := scanSupportTicket(tx.QueryRowContext(ctx, `
		SELECT `+supportTicketColumns+`
		FROM support_tickets
		WHERE ticket_id = ? AND visitor_token_hash = ? AND visitor_token_hash != '' AND (account_id = '' OR account_id = ?)
	`, ticketID, visitorTokenHash, accountID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportTicket{}, false, storage.ErrNotFound
		}
		return storage.SupportTicket{}, false, err
	}
	changed := false
	if ticket.AccountID == "" {
		if ticket.Status == "closed" {
			return storage.SupportTicket{}, false, storage.ErrSupportTicketClosed
		}
		isActive := ticket.Status == "open" || ticket.Status == "waiting_on_user" || ticket.Status == "escalated"
		if isActive && maxOpenPerAccount > 0 {
			var openCount int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM support_tickets
				WHERE account_id = ? AND status IN ('open', 'waiting_on_user', 'escalated')
			`, accountID).Scan(&openCount); err != nil {
				return storage.SupportTicket{}, false, err
			}
			if openCount >= maxOpenPerAccount {
				return storage.SupportTicket{}, false, storage.ErrSupportOpenLimitReached
			}
		}
		nowUTC := now.UTC()
		// Clear unverified visitor_email and revoke visitor_token_hash on claim
		// so post-claim private replies can never email an attacker-supplied
		// address and the anonymous token can never be replayed.
		if _, err := tx.ExecContext(ctx, `
			UPDATE support_tickets
			SET account_id = ?, visitor_email = '', visitor_token_hash = '', updated_at = ?
			WHERE ticket_id = ? AND account_id = ''
		`, accountID, encodeSupportTime(nowUTC), ticket.TicketID); err != nil {
			return storage.SupportTicket{}, false, err
		}
		ticket.AccountID = accountID
		ticket.VisitorEmail = ""
		ticket.VisitorTokenHash = ""
		ticket.UpdatedAt = nowUTC
		changed = true
	}
	if err := tx.Commit(); err != nil {
		return storage.SupportTicket{}, false, err
	}
	return ticket, changed, nil
}

func (s *Store) AdminListSupportTickets(ctx context.Context, filter storage.SupportTicketAdminFilter) ([]storage.SupportTicketSummary, error) {
	limit := clampSupportLimit(filter.Limit)
	var clauses []string
	var args []any
	if filter.Status != "" {
		clauses = append(clauses, "t.status = ?")
		args = append(args, filter.Status)
	}
	if filter.Category != "" {
		clauses = append(clauses, "t.category = ?")
		args = append(args, filter.Category)
	}
	if filter.Channel != "" {
		clauses = append(clauses, "t.channel = ?")
		args = append(args, filter.Channel)
	}
	if filter.HandlerMode != "" {
		clauses = append(clauses, "t.handler_mode = ?")
		args = append(args, filter.HandlerMode)
	}
	if filter.AccountID != "" {
		clauses = append(clauses, "t.account_id = ?")
		args = append(args, filter.AccountID)
	}
	switch filter.HasAccount {
	case "true":
		clauses = append(clauses, "t.account_id != ''")
	case "false":
		clauses = append(clauses, "t.account_id = ''")
	}
	if filter.AgentScope {
		clauses = append(clauses, "t.status IN ('open', 'waiting_on_user', 'resolved') AND t.handler_mode != 'human_only'")
	}
	if filter.PendingDraft {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM support_ticket_drafts d WHERE d.ticket_id = t.ticket_id AND d.state = 'pending')")
	}
	if filter.AwaitingReply {
		clauses = append(clauses, "COALESCE((SELECT m3.sender_role FROM support_ticket_messages m3 WHERE m3.ticket_id = t.ticket_id AND m3.is_internal_note = 0 ORDER BY m3.created_at DESC, m3.message_id DESC LIMIT 1), '') = 'user'")
	}
	if !filter.BeforeUpdatedAt.IsZero() {
		// Keyset pagination in (updated_at DESC, ticket_id DESC) order.
		clauses = append(clauses, "(t.updated_at < ? OR (t.updated_at = ? AND t.ticket_id < ?))")
		enc := encodeSupportTime(filter.BeforeUpdatedAt)
		args = append(args, enc, enc, filter.BeforeTicketID)
	}
	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			t.ticket_id, t.account_id, t.visitor_email, t.channel, t.category, t.subject,
			t.status, t.priority, t.handler_mode, t.attached_request_id, t.source_page,
			(SELECT COUNT(*) FROM support_ticket_messages m WHERE m.ticket_id = t.ticket_id AND m.is_internal_note = 0) AS message_count,
			COALESCE((SELECT m2.sender_role FROM support_ticket_messages m2 WHERE m2.ticket_id = t.ticket_id AND m2.is_internal_note = 0 ORDER BY m2.created_at DESC, m2.message_id DESC LIMIT 1), '') AS last_sender_role,
			t.created_at, t.updated_at, t.closed_at
		FROM support_tickets t
		`+where+`
		ORDER BY t.updated_at DESC, t.ticket_id DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]storage.SupportTicketSummary, 0, 32)
	for rows.Next() {
		item, err := scanSupportTicketSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) AdminGetSupportTicket(ctx context.Context, ticketID string) (storage.SupportTicket, []storage.SupportTicketMessage, error) {
	if ticketID == "" {
		return storage.SupportTicket{}, nil, storage.ErrNotFound
	}
	ticket, err := scanSupportTicket(s.db.QueryRowContext(ctx, `
		SELECT `+supportTicketColumns+`
		FROM support_tickets
		WHERE ticket_id = ?
	`, ticketID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportTicket{}, nil, storage.ErrNotFound
		}
		return storage.SupportTicket{}, nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at
		FROM support_ticket_messages
		WHERE ticket_id = ?
		ORDER BY created_at ASC, message_id ASC
	`, ticketID)
	if err != nil {
		return storage.SupportTicket{}, nil, err
	}
	msgs, err := scanSupportMessages(rows)
	if err != nil {
		return storage.SupportTicket{}, nil, err
	}
	return ticket, msgs, nil
}

func (s *Store) AdminReplySupportTicket(ctx context.Context, p storage.SupportAdminReplyParams) (storage.SupportAdminReplyResult, error) {
	var none storage.SupportAdminReplyResult
	if p.TicketID == "" {
		return none, storage.ErrNotFound
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return none, err
	}
	defer tx.Rollback()

	ticket, err := scanSupportTicket(tx.QueryRowContext(ctx, `
		SELECT `+supportTicketColumns+`
		FROM support_tickets
		WHERE ticket_id = ?
	`, p.TicketID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return none, storage.ErrNotFound
		}
		return none, err
	}
	if p.NextStatus != "" && !validSupportStatuses[p.NextStatus] {
		return none, errors.New("invalid support ticket status")
	}
	if p.SetHandlerMode != "" && !validSupportHandlerModes[p.SetHandlerMode] {
		return none, errors.New("invalid support handler mode")
	}
	if p.Message.SenderRole != "agent" && p.Message.SenderRole != "approver" && p.Message.SenderRole != "operator" {
		return none, errors.New("invalid support sender role")
	}
	if p.AgentToken && p.Message.SenderRole != "agent" {
		return none, errors.New("support agent token may only reply as agent")
	}
	if p.Message.SenderRole == "agent" && (ticket.HandlerMode == "human_only" || ticket.Status == "escalated") {
		return none, storage.ErrSupportHumanTakeover
	}
	if p.Message.SenderRole == "agent" && p.SetHandlerMode != "" && p.SetHandlerMode != "human_only" {
		return none, storage.ErrSupportHumanTakeover
	}
	if p.Message.SenderRole == "agent" && p.NextStatus == "closed" {
		return none, storage.ErrSupportHumanTakeover
	}
	if ticket.Status == "closed" && (p.RequireOperatorForReopen || p.Message.SenderRole == "agent" || p.NextStatus == "" || p.NextStatus == "closed") {
		return none, storage.ErrSupportTicketClosed
	}

	var totalMsgs int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id = ?`, ticket.TicketID).Scan(&totalMsgs); err != nil {
		return none, err
	}
	if totalMsgs >= supportMaxThreadMessages {
		return none, storage.ErrSupportMessageLimitReached
	}

	nowUTC := p.Now.UTC()
	if p.AgentToken && ticket.HandlerMode == "agent_copilot" {
		return s.storeAgentDraftTx(ctx, tx, ticket, p, nowUTC)
	}

	msg := p.Message
	msg.TicketID = ticket.TicketID
	msg.IsInternalNote = false
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = nowUTC
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO support_ticket_messages (message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at)
		VALUES (?, ?, ?, ?, ?, 0, ?)
	`, msg.MessageID, msg.TicketID, msg.SenderRole, msg.SenderLabel, msg.Body, encodeSupportTime(msg.CreatedAt)); err != nil {
		return none, err
	}

	// Note: operator-initiated reopens (explicit NextStatus on a closed ticket)
	// intentionally bypass maxOpenPerAccount so humans can always follow up.
	nextStatus := ticket.Status
	if p.NextStatus != "" {
		nextStatus = p.NextStatus
	}
	nextMode := ticket.HandlerMode
	if p.NextStatus == "escalated" {
		// Escalating always locks the thread for human handling.
		nextMode = "human_only"
	} else if p.SetHandlerMode != "" {
		nextMode = p.SetHandlerMode
	} else if msg.SenderRole == "operator" || msg.SenderRole == "approver" {
		nextMode = "human_only"
	}
	closedAt := ticket.ClosedAt
	if nextStatus == "closed" && closedAt.IsZero() {
		closedAt = nowUTC
	} else if p.NextStatus != "" && p.NextStatus != "closed" {
		closedAt = time.Time{}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE support_tickets
		SET status = ?, handler_mode = ?, updated_at = ?, closed_at = ?
		WHERE ticket_id = ?
	`, nextStatus, nextMode, encodeSupportTime(nowUTC), encodeSupportTime(closedAt), ticket.TicketID); err != nil {
		return none, err
	}

	ticket.Status = nextStatus
	ticket.HandlerMode = nextMode
	ticket.UpdatedAt = nowUTC
	ticket.ClosedAt = closedAt

	if err := tx.Commit(); err != nil {
		return none, err
	}
	return storage.SupportAdminReplyResult{Ticket: ticket, Message: &msg}, nil
}

// storeAgentDraftTx holds an agent-token reply on an agent_copilot ticket as
// a pending draft. Nothing becomes customer-visible until an operator
// approves it. A hand-off to a human (escalated / human_only) still applies
// at once, because it only takes the agent out of the loop.
func (s *Store) storeAgentDraftTx(ctx context.Context, tx *immediateTx, ticket storage.SupportTicket, p storage.SupportAdminReplyParams, nowUTC time.Time) (storage.SupportAdminReplyResult, error) {
	var none storage.SupportAdminReplyResult
	if p.DraftID == "" {
		return none, errors.New("support draft id required")
	}
	var pending int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM support_ticket_drafts WHERE ticket_id = ? AND state = 'pending'
	`, ticket.TicketID).Scan(&pending); err != nil {
		return none, err
	}
	if pending >= supportMaxPendingDrafts {
		return none, storage.ErrSupportDraftLimitReached
	}
	handOff := p.NextStatus == "escalated" || p.SetHandlerMode == "human_only"
	proposed := ""
	if !handOff {
		switch p.NextStatus {
		case "", "open", "waiting_on_user", "resolved":
			proposed = p.NextStatus
		default:
			return none, storage.ErrSupportHumanTakeover
		}
	}
	draft := storage.SupportTicketDraft{
		DraftID: p.DraftID, TicketID: ticket.TicketID, SenderLabel: p.Message.SenderLabel, Body: p.Message.Body,
		ProposedNextStatus: proposed, State: "pending", CreatedAt: nowUTC,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO support_ticket_drafts (draft_id, ticket_id, sender_label, body, proposed_next_status, state, created_at)
		VALUES (?, ?, ?, ?, ?, 'pending', ?)
	`, draft.DraftID, draft.TicketID, draft.SenderLabel, draft.Body, draft.ProposedNextStatus, encodeSupportTime(nowUTC)); err != nil {
		return none, err
	}
	if handOff {
		nextStatus := ticket.Status
		if p.NextStatus == "escalated" {
			nextStatus = "escalated"
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE support_tickets SET status = ?, handler_mode = 'human_only', updated_at = ? WHERE ticket_id = ?
		`, nextStatus, encodeSupportTime(nowUTC), ticket.TicketID); err != nil {
			return none, err
		}
		ticket.Status = nextStatus
		ticket.HandlerMode = "human_only"
		ticket.UpdatedAt = nowUTC
	}
	if err := tx.Commit(); err != nil {
		return none, err
	}
	return storage.SupportAdminReplyResult{Ticket: ticket, Draft: &draft}, nil
}

func scanSupportDrafts(rows *sql.Rows) ([]storage.SupportTicketDraft, error) {
	defer rows.Close()
	out := make([]storage.SupportTicketDraft, 0, 4)
	for rows.Next() {
		var d storage.SupportTicketDraft
		var createdAt, decidedAt string
		if err := rows.Scan(&d.DraftID, &d.TicketID, &d.SenderLabel, &d.Body, &d.ProposedNextStatus, &d.State, &d.MessageID, &createdAt, &decidedAt); err != nil {
			return nil, err
		}
		d.CreatedAt = decodeSupportTime(createdAt)
		d.DecidedAt = decodeSupportTime(decidedAt)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const supportDraftColumns = `draft_id, ticket_id, sender_label, body, proposed_next_status, state, message_id, created_at, decided_at`

// AdminListSupportDrafts returns a ticket's drafts, pending first, newest
// decided last. Admin surfaces only.
func (s *Store) AdminListSupportDrafts(ctx context.Context, ticketID string) ([]storage.SupportTicketDraft, error) {
	if ticketID == "" {
		return []storage.SupportTicketDraft{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+supportDraftColumns+`
		FROM support_ticket_drafts
		WHERE ticket_id = ?
		ORDER BY CASE state WHEN 'pending' THEN 0 ELSE 1 END, created_at ASC, draft_id ASC
		LIMIT ?
	`, ticketID, supportMaxListedDrafts)
	if err != nil {
		return nil, err
	}
	return scanSupportDrafts(rows)
}

// AdminDecideSupportDraft approves or discards a pending draft. Approval
// publishes the (optionally edited) body as a visible agent message and
// applies the proposed or overriding status. Handler mode is unchanged:
// approving a draft is not a human takeover.
func (s *Store) AdminDecideSupportDraft(ctx context.Context, p storage.SupportDraftDecisionParams) (storage.SupportTicket, storage.SupportTicketDraft, *storage.SupportTicketMessage, error) {
	var noT storage.SupportTicket
	var noD storage.SupportTicketDraft
	if p.TicketID == "" || p.DraftID == "" {
		return noT, noD, nil, storage.ErrNotFound
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return noT, noD, nil, err
	}
	defer tx.Rollback()

	ticket, err := scanSupportTicket(tx.QueryRowContext(ctx, `
		SELECT `+supportTicketColumns+` FROM support_tickets WHERE ticket_id = ?
	`, p.TicketID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return noT, noD, nil, storage.ErrNotFound
		}
		return noT, noD, nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT `+supportDraftColumns+` FROM support_ticket_drafts WHERE draft_id = ? AND ticket_id = ?
	`, p.DraftID, p.TicketID)
	if err != nil {
		return noT, noD, nil, err
	}
	drafts, err := scanSupportDrafts(rows)
	if err != nil {
		return noT, noD, nil, err
	}
	if len(drafts) == 0 {
		return noT, noD, nil, storage.ErrNotFound
	}
	draft := drafts[0]
	if draft.State != "pending" {
		return noT, noD, nil, storage.ErrSupportDraftNotPending
	}
	nowUTC := p.Now.UTC()

	if !p.Approve {
		if _, err := tx.ExecContext(ctx, `
			UPDATE support_ticket_drafts SET state = 'discarded', decided_at = ? WHERE draft_id = ? AND state = 'pending'
		`, encodeSupportTime(nowUTC), draft.DraftID); err != nil {
			return noT, noD, nil, err
		}
		draft.State = "discarded"
		draft.DecidedAt = nowUTC
		if err := tx.Commit(); err != nil {
			return noT, noD, nil, err
		}
		return ticket, draft, nil, nil
	}

	if ticket.Status == "closed" {
		return noT, noD, nil, storage.ErrSupportTicketClosed
	}
	if p.MessageID == "" {
		return noT, noD, nil, errors.New("support message id required")
	}
	nextStatus := draft.ProposedNextStatus
	if p.NextStatus != "" {
		nextStatus = p.NextStatus
	}
	switch nextStatus {
	case "", "open", "waiting_on_user", "resolved", "escalated":
	default:
		return noT, noD, nil, errors.New("invalid support draft status")
	}
	var totalMsgs int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id = ?`, ticket.TicketID).Scan(&totalMsgs); err != nil {
		return noT, noD, nil, err
	}
	if totalMsgs >= supportMaxThreadMessages {
		return noT, noD, nil, storage.ErrSupportMessageLimitReached
	}
	body := draft.Body
	if p.EditedBody != "" {
		body = p.EditedBody
	}
	msg := storage.SupportTicketMessage{
		MessageID: p.MessageID, TicketID: ticket.TicketID, SenderRole: "agent", SenderLabel: draft.SenderLabel,
		Body: body, CreatedAt: nowUTC,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO support_ticket_messages (message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at)
		VALUES (?, ?, 'agent', ?, ?, 0, ?)
	`, msg.MessageID, msg.TicketID, msg.SenderLabel, msg.Body, encodeSupportTime(nowUTC)); err != nil {
		return noT, noD, nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE support_ticket_drafts SET state = 'approved', message_id = ?, decided_at = ? WHERE draft_id = ? AND state = 'pending'
	`, msg.MessageID, encodeSupportTime(nowUTC), draft.DraftID); err != nil {
		return noT, noD, nil, err
	}
	if nextStatus == "" {
		nextStatus = ticket.Status
	}
	nextMode := ticket.HandlerMode
	if nextStatus == "escalated" {
		nextMode = "human_only"
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE support_tickets SET status = ?, handler_mode = ?, updated_at = ? WHERE ticket_id = ?
	`, nextStatus, nextMode, encodeSupportTime(nowUTC), ticket.TicketID); err != nil {
		return noT, noD, nil, err
	}
	ticket.Status = nextStatus
	ticket.HandlerMode = nextMode
	ticket.UpdatedAt = nowUTC
	draft.State = "approved"
	draft.MessageID = msg.MessageID
	draft.DecidedAt = nowUTC
	if err := tx.Commit(); err != nil {
		return noT, noD, nil, err
	}
	return ticket, draft, &msg, nil
}

// PruneVisitorSupportTickets deletes anonymous (never claimed) visitor
// threads whose last update is older than idleBefore, closed or not, with
// their messages and drafts. Threads a human still owns (human_only or
// escalated, not resolved/closed) or that hold a pending draft are kept
// until humanIdleBefore, which should be earlier. Past that, the thread and
// any draft nobody reviewed are deleted together; that is intended. Account-bound tickets are never pruned here. It deletes
// at most batch tickets per call and returns how many it deleted.
func (s *Store) PruneVisitorSupportTickets(ctx context.Context, idleBefore, humanIdleBefore time.Time, batch int) (int64, error) {
	if idleBefore.IsZero() {
		return 0, nil
	}
	if humanIdleBefore.IsZero() || humanIdleBefore.After(idleBefore) {
		humanIdleBefore = idleBefore
	}
	if batch <= 0 || batch > 1000 {
		batch = 200
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
		SELECT ticket_id FROM support_tickets
		WHERE account_id = ''
		  AND status IN ('open', 'waiting_on_user', 'escalated', 'resolved', 'closed')
		  AND updated_at < ?
		  AND (updated_at < ? OR NOT (status = 'escalated' OR (handler_mode = 'human_only' AND status IN ('open', 'waiting_on_user'))
		       OR EXISTS (SELECT 1 FROM support_ticket_drafts d WHERE d.ticket_id = support_tickets.ticket_id AND d.state = 'pending')))
		LIMIT ?
	`, encodeSupportTime(idleBefore), encodeSupportTime(humanIdleBefore), batch)
	if err != nil {
		return 0, err
	}
	var ids []any
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(ids) == 0 {
		return 0, nil
	}
	in := placeholders(len(ids))
	for _, stmt := range []string{
		`DELETE FROM support_ticket_drafts WHERE ticket_id IN (` + in + `)`,
		`DELETE FROM support_ticket_messages WHERE ticket_id IN (` + in + `)`,
		`DELETE FROM support_tickets WHERE account_id = '' AND ticket_id IN (` + in + `)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, ids...); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(ids)), nil
}

func (s *Store) AdminPatchSupportTicket(ctx context.Context, p storage.SupportAdminPatchParams) (storage.SupportTicket, *storage.SupportTicketMessage, error) {
	if p.TicketID == "" {
		return storage.SupportTicket{}, nil, storage.ErrNotFound
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.SupportTicket{}, nil, err
	}
	defer tx.Rollback()

	ticket, err := scanSupportTicket(tx.QueryRowContext(ctx, `
		SELECT `+supportTicketColumns+`
		FROM support_tickets
		WHERE ticket_id = ?
	`, p.TicketID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportTicket{}, nil, storage.ErrNotFound
		}
		return storage.SupportTicket{}, nil, err
	}

	if (p.Status != "" && !validSupportStatuses[p.Status]) ||
		(p.Priority != "" && !validSupportPriorities[p.Priority]) ||
		(p.HandlerMode != "" && !validSupportHandlerModes[p.HandlerMode]) ||
		(p.Category != "" && !validSupportCategories[p.Category]) {
		return storage.SupportTicket{}, nil, errors.New("invalid support ticket patch field")
	}
	if p.RequireOperatorForReopen && ticket.Status == "closed" &&
		(p.Status != "" || p.Priority != "" || p.Category != "" || p.HandlerMode != "") {
		return storage.SupportTicket{}, nil, storage.ErrSupportTicketClosed
	}
	agentOnly := p.RequireOperatorForReopen && !p.ApproverToken
	if agentOnly && p.Status == "closed" {
		return storage.SupportTicket{}, nil, storage.ErrSupportHumanTakeover
	}
	if agentOnly && p.HandlerMode != "" && p.HandlerMode != "human_only" {
		return storage.SupportTicket{}, nil, storage.ErrSupportHumanTakeover
	}
	if agentOnly && ticket.Status == "escalated" && p.Status != "" && p.Status != "escalated" {
		return storage.SupportTicket{}, nil, storage.ErrSupportHumanTakeover
	}
	if agentOnly && ticket.HandlerMode == "human_only" &&
		((p.HandlerMode != "" && p.HandlerMode != "human_only") || (p.Status != "" && p.Status != ticket.Status) || p.Priority != "" || p.Category != "") {
		return storage.SupportTicket{}, nil, storage.ErrSupportHumanTakeover
	}
	if agentOnly && ticket.Status == "escalated" && (p.Priority != "" || p.Category != "") {
		return storage.SupportTicket{}, nil, storage.ErrSupportHumanTakeover
	}
	if agentOnly && p.Status == "escalated" && p.HandlerMode != "" && p.HandlerMode != "human_only" {
		return storage.SupportTicket{}, nil, storage.ErrSupportHumanTakeover
	}
	// On agent_copilot the agent changes nothing the customer sees (status,
	// category, or updated_at via priority) without an operator: it may only
	// hand the ticket to a human or add internal notes.
	if agentOnly && ticket.HandlerMode == "agent_copilot" &&
		((p.Status != "" && p.Status != "escalated") || p.Priority != "" || p.Category != "") {
		return storage.SupportTicket{}, nil, storage.ErrSupportHumanTakeover
	}
	nextStatus := ticket.Status
	if p.Status != "" {
		nextStatus = p.Status
	}
	nextPriority := ticket.Priority
	if p.Priority != "" {
		nextPriority = p.Priority
	}
	nextMode := ticket.HandlerMode
	if p.Status == "escalated" {
		nextMode = "human_only"
	} else if p.HandlerMode != "" {
		nextMode = p.HandlerMode
	}
	nextCategory := ticket.Category
	if p.Category != "" {
		nextCategory = p.Category
	}
	nowUTC := p.Now.UTC()
	closedAt := ticket.ClosedAt
	if nextStatus == "closed" && closedAt.IsZero() {
		closedAt = nowUTC
	} else if p.Status != "" && p.Status != "closed" {
		closedAt = time.Time{}
	}

	var insertedNote *storage.SupportTicketMessage
	if p.InternalNote != nil {
		if p.InternalNote.SenderRole != "agent" && p.InternalNote.SenderRole != "approver" && p.InternalNote.SenderRole != "operator" {
			return storage.SupportTicket{}, nil, errors.New("invalid support internal note sender role")
		}
		var totalMsgs int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id = ?`, ticket.TicketID).Scan(&totalMsgs); err != nil {
			return storage.SupportTicket{}, nil, err
		}
		if totalMsgs >= supportMaxThreadMessages {
			return storage.SupportTicket{}, nil, storage.ErrSupportMessageLimitReached
		}
		if p.InternalNote.SenderRole == "agent" {
			// Keep a runaway agent from using up the thread for the customer.
			var agentNotes int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id = ? AND sender_role = 'agent' AND is_internal_note = 1
			`, ticket.TicketID).Scan(&agentNotes); err != nil {
				return storage.SupportTicket{}, nil, err
			}
			if agentNotes >= supportMaxAgentNotes {
				return storage.SupportTicket{}, nil, storage.ErrSupportMessageLimitReached
			}
		}
		note := *p.InternalNote
		note.TicketID = ticket.TicketID
		note.IsInternalNote = true
		if note.CreatedAt.IsZero() {
			note.CreatedAt = nowUTC
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO support_ticket_messages (message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at)
			VALUES (?, ?, ?, ?, ?, 1, ?)
		`, note.MessageID, note.TicketID, note.SenderRole, note.SenderLabel, note.Body, encodeSupportTime(note.CreatedAt)); err != nil {
			return storage.SupportTicket{}, nil, err
		}
		insertedNote = &note
	}

	// Only bump buyer-visible updated_at when buyer-visible fields changed.
	metadataChanged := p.Status != "" || p.Priority != "" || p.HandlerMode != "" || p.Category != ""
	nextUpdatedAt := ticket.UpdatedAt
	if metadataChanged {
		nextUpdatedAt = nowUTC
		if _, err := tx.ExecContext(ctx, `
			UPDATE support_tickets
			SET status = ?, priority = ?, handler_mode = ?, category = ?, updated_at = ?, closed_at = ?
			WHERE ticket_id = ?
		`, nextStatus, nextPriority, nextMode, nextCategory, encodeSupportTime(nextUpdatedAt), encodeSupportTime(closedAt), ticket.TicketID); err != nil {
			return storage.SupportTicket{}, nil, err
		}
	}

	ticket.Status = nextStatus
	ticket.Priority = nextPriority
	ticket.HandlerMode = nextMode
	ticket.Category = nextCategory
	ticket.UpdatedAt = nextUpdatedAt
	ticket.ClosedAt = closedAt

	if err := tx.Commit(); err != nil {
		return storage.SupportTicket{}, nil, err
	}
	return ticket, insertedNote, nil
}

// ensureSupportTicketMessagesApproverRole widens the sender_role CHECK
// constraint on existing databases to accept 'approver' and stamps schema
// migration v20 atomically.
func (s *Store) ensureSupportTicketMessagesApproverRole(ctx context.Context) error {
	var sqlText string
	err := s.db.QueryRowContext(ctx, `
		SELECT sql FROM sqlite_master
		WHERE type = 'table' AND name = 'support_ticket_messages'`).Scan(&sqlText)
	if err != nil {
		return err
	}
	if strings.Contains(sqlText, "'approver'") {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() {
		_, _ = s.db.ExecContext(ctx, `PRAGMA foreign_keys = ON`)
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `ALTER TABLE support_ticket_messages RENAME TO support_ticket_messages_legacy`); err != nil {
		return fmt.Errorf("rename support_ticket_messages for approver role migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE support_ticket_messages (
	message_id TEXT PRIMARY KEY,
	ticket_id TEXT NOT NULL REFERENCES support_tickets(ticket_id),
	sender_role TEXT NOT NULL CHECK (sender_role IN ('user', 'agent', 'approver', 'operator')),
	sender_label TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL,
	is_internal_note INTEGER NOT NULL DEFAULT 0 CHECK (is_internal_note IN (0, 1)),
	created_at TEXT NOT NULL
)`); err != nil {
		return fmt.Errorf("create support_ticket_messages with approver role: %w", err)
	}
	const cols = `message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at`
	if _, err := tx.ExecContext(ctx, `INSERT INTO support_ticket_messages (`+cols+`) SELECT `+cols+` FROM support_ticket_messages_legacy`); err != nil {
		return fmt.Errorf("copy support_ticket_messages rows for approver role migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE support_ticket_messages_legacy`); err != nil {
		return fmt.Errorf("drop legacy support_ticket_messages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_support_messages_ticket_created ON support_ticket_messages(ticket_id, created_at ASC, message_id ASC)`); err != nil {
		return fmt.Errorf("recreate support_ticket_messages index: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(20, ?)`,
		encodeTime(time.Now().UTC())); err != nil {
		return fmt.Errorf("stamp schema_migrations v20 inside support_ticket_messages approver migration tx: %w", err)
	}
	return tx.Commit()
}
