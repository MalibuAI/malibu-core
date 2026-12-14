package sellermarket

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// A seller bind ticket proves a fresh GitHub sign-in. The OAuth callback
// issues one for action=seller_bind, and a console seller's first payout
// wallet bind must spend it, so an account API key alone can never bind a
// wallet. Only its SHA-256 is stored.
const (
	SellerBindTicketPrefix = "msbt_"
	SellerBindTicketTTL    = 10 * time.Minute
	sellerBindTicketBytes  = 32
)

// ErrBindTicketInvalid covers a missing, unknown, foreign, expired or spent ticket.
var ErrBindTicketInvalid = errors.New("seller_bind_ticket_invalid")

func bindTicketHash(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	body, ok := strings.CutPrefix(raw, SellerBindTicketPrefix)
	if !ok || len(body) != 2*sellerBindTicketBytes {
		return "", false
	}
	if _, err := hex.DecodeString(body); err != nil {
		return "", false
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:]), true
}

// IssueBindTicket mints a ticket for account. It replaces the account's
// unspent tickets, so only the newest sign-in can bind.
func (s *Store) IssueBindTicket(ctx context.Context, account string, now time.Time) (string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return "", errors.New("seller bind ticket: account required")
	}
	buf := make([]byte, sellerBindTicketBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	raw := SellerBindTicketPrefix + hex.EncodeToString(buf)
	hash, _ := bindTicketHash(raw)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM seller_bind_tickets WHERE expires_at <= ? OR seller_account_id = ?`, formatFixedTime(now), account); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO seller_bind_tickets (ticket_hash, seller_account_id, expires_at, used) VALUES (?, ?, ?, 0)`,
			hash, account, formatFixedTime(now.Add(SellerBindTicketTTL)))
		return err
	})
	if err != nil {
		return "", err
	}
	return raw, nil
}

const bindTicketLive = `ticket_hash = ? AND seller_account_id = ? AND used = 0 AND expires_at > ?`

// CheckBindTicket reports whether raw is a live ticket of account without
// spending it, so a request that fails later checks keeps its ticket.
func (s *Store) CheckBindTicket(ctx context.Context, raw, account string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	hash, ok := bindTicketHash(raw)
	if !ok || strings.TrimSpace(account) == "" {
		return ErrBindTicketInvalid
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_bind_tickets WHERE `+bindTicketLive, hash, account, formatFixedTime(now)).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return ErrBindTicketInvalid
	}
	return nil
}

// ConsumeBindTicket spends a live ticket of account exactly once.
func (s *Store) ConsumeBindTicket(ctx context.Context, raw, account string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	hash, ok := bindTicketHash(raw)
	if !ok || strings.TrimSpace(account) == "" {
		return ErrBindTicketInvalid
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE seller_bind_tickets SET used = 1 WHERE `+bindTicketLive, hash, account, formatFixedTime(now))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrBindTicketInvalid
		}
		return nil
	})
}
