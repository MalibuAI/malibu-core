package sellermarket

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// Report actions, one per seller that held a reported key, worked by the
// report worker.
const (
	ReportActionFreeze = "freeze" // Coordinator freeze; it refuses partners, which then page
	ReportActionPage   = "page"   // operator review, no auto-freeze

	ReportActionPending     = "pending"
	ReportActionDone        = "done"
	ReportActionNeedsReview = "needs_review" // paged: an operator must act
)

// reportSchema is created at open like denySchema; no table stores a
// plaintext key. seller_key_holders remembers every seller that ever listed
// a key, so deleting an offer before a report does not escape the freeze.
// seller_key_reports is the retained report history; removing a deny-list
// entry never deletes it.
const reportSchema = `
CREATE TABLE IF NOT EXISTS seller_key_holders (
	key_fingerprint TEXT NOT NULL,
	seller_account_id TEXT NOT NULL,
	first_seen_at TEXT NOT NULL,
	PRIMARY KEY (key_fingerprint, seller_account_id)
);
CREATE TABLE IF NOT EXISTS seller_key_reports (
	provider_id TEXT NOT NULL,
	key_fingerprint TEXT NOT NULL,
	reporter_ip TEXT NOT NULL,
	reported_at TEXT NOT NULL,
	PRIMARY KEY (provider_id, key_fingerprint)
);
CREATE TABLE IF NOT EXISTS seller_report_actions (
	case_id TEXT PRIMARY KEY,
	provider_id TEXT NOT NULL,
	key_fingerprint TEXT NOT NULL,
	seller_account_id TEXT NOT NULL,
	action TEXT NOT NULL,
	status TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	reporter_ip TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_seller_report_actions_status ON seller_report_actions(status, updated_at);
CREATE INDEX IF NOT EXISTS idx_seller_report_actions_key ON seller_report_actions(key_fingerprint, seller_account_id);`

// ReportAction is one seller's case for a stolen-key report.
type ReportAction struct {
	CaseID          string `json:"case_id"`
	ProviderID      string `json:"provider_id"`
	KeyFingerprint  string `json:"key_fingerprint"`
	SellerAccountID string `json:"seller_account_id"`
	Action          string `json:"action"`
	Status          string `json:"status"`
	Attempts        int    `json:"attempts"`
	LastError       string `json:"last_error,omitempty"`
	ReporterIP      string `json:"reporter_ip,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// NewCaseID mints a random case ID, never derived from the key or provider.
func NewCaseID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "skr_" + hex.EncodeToString(b[:]), nil
}

// recordKeyHolderTx remembers that sellerAccountID listed fp.
func recordKeyHolderTx(ctx context.Context, conn *sql.Conn, fp, sellerAccountID string, now time.Time) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO seller_key_holders (key_fingerprint, seller_account_id, first_seen_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
		fp, sellerAccountID, formatFixedTime(now))
	return err
}

// KeyEverListed reports whether any seller holds or once held fp. A report
// of a key nobody listed needs no write transaction.
func (s *Store) KeyEverListed(ctx context.Context, fp string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM seller_offers WHERE key_fingerprint = ?1) + (SELECT COUNT(*) FROM seller_key_holders WHERE key_fingerprint = ?1)`, fp).Scan(&n)
	return n > 0, err
}

// RecordStolenKeyReport applies a stolen-key report (SPEC-056 R009) in one
// transaction. When any seller holds or once held fp, it stops every offer
// with the key, deny-lists it, keeps the report history and opens one
// pending case per holder that has no case for this key yet, so a replay
// never re-freezes a seller while a later holder still gets a case. A key
// an operator imported before any report pages (the operator chose not to
// freeze for it). opened lists the sellers that got a new case; stopped
// counts sellers whose offers this report stopped.
func (s *Store) RecordStolenKeyReport(ctx context.Context, providerID, fp, reporterIP string, now time.Time) (opened []string, stopped int, err error) {
	if strings.TrimSpace(providerID) == "" || fp == "" {
		return nil, 0, fmt.Errorf("%w: report needs provider and fingerprint", ErrInvalidOffer)
	}
	stamp := formatFixedTime(now)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		sellers, err := sellersWithKeyTx(ctx, conn, fp)
		if err != nil || len(sellers) == 0 {
			return err
		}
		var imported int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_credential_denylist WHERE key_fingerprint = ? AND removed_at = '' AND source = ?`, fp, DenySourceImport).Scan(&imported); err != nil {
			return err
		}
		stoppedSellers, err := stopOffersTx(ctx, conn, fp, now)
		if err != nil {
			return err
		}
		stopped = len(stoppedSellers)
		if err := denyTx(ctx, conn, fp, DenySourceReport, now); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO seller_key_reports (provider_id, key_fingerprint, reporter_ip, reported_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`, providerID, fp, reporterIP, stamp); err != nil {
			return err
		}
		action := ReportActionFreeze
		if imported > 0 {
			action = ReportActionPage
		}
		for _, sa := range sellers {
			var seen int
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_report_actions WHERE key_fingerprint = ? AND seller_account_id = ?`, fp, sa).Scan(&seen); err != nil {
				return err
			}
			if seen > 0 {
				continue
			}
			cid, err := NewCaseID()
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
INSERT INTO seller_report_actions (case_id, provider_id, key_fingerprint, seller_account_id, action, status, reporter_ip, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, cid, providerID, fp, sa, action, ReportActionPending, reporterIP, stamp, formatFixedTime(time.Time{})); err != nil {
				return err
			}
			opened = append(opened, sa)
		}
		return nil
	})
	return opened, stopped, err
}

// sellersWithKeyTx lists every seller that holds an offer with fp (in any
// status) or once did.
func sellersWithKeyTx(ctx context.Context, conn *sql.Conn, fp string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `
SELECT seller_account_id FROM seller_offers WHERE key_fingerprint = ?1
UNION SELECT seller_account_id FROM seller_key_holders WHERE key_fingerprint = ?1
ORDER BY 1`, fp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sa string
		if err := rows.Scan(&sa); err != nil {
			return nil, err
		}
		out = append(out, sa)
	}
	return out, rows.Err()
}

const reportActionCols = `case_id, provider_id, key_fingerprint, seller_account_id, action, status, attempts, last_error, reporter_ip, created_at, updated_at`

func scanReportActions(rows *sql.Rows) ([]ReportAction, error) {
	defer rows.Close()
	out := []ReportAction{}
	for rows.Next() {
		var a ReportAction
		if err := rows.Scan(&a.CaseID, &a.ProviderID, &a.KeyFingerprint, &a.SellerAccountID, &a.Action, &a.Status, &a.Attempts, &a.LastError, &a.ReporterIP, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListReportActions returns cases, newest first; status "" lists all
// (operator view).
func (s *Store) ListReportActions(ctx context.Context, status string, limit int) ([]ReportAction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reportActionCols+` FROM seller_report_actions WHERE ?1 = '' OR status = ?1 ORDER BY created_at DESC, case_id LIMIT ?2`, status, clampList(limit))
	if err != nil {
		return nil, err
	}
	return scanReportActions(rows)
}

// DueReportActions returns pending cases not tried since before, oldest
// attempt first, so no case starves behind newer ones.
func (s *Store) DueReportActions(ctx context.Context, before time.Time, limit int) ([]ReportAction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reportActionCols+` FROM seller_report_actions WHERE status = ? AND updated_at <= ? ORDER BY updated_at, created_at, case_id LIMIT ?`,
		ReportActionPending, formatFixedTime(before), clampList(limit))
	if err != nil {
		return nil, err
	}
	return scanReportActions(rows)
}

// ClaimReportAction takes one attempt at a pending case last tried at
// a.UpdatedAt. Only one worker, across every Gateway colour sharing the DB,
// wins a given attempt; the loser skips the case.
func (s *Store) ClaimReportAction(ctx context.Context, a ReportAction, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE seller_report_actions SET attempts = attempts + 1, updated_at = ? WHERE case_id = ? AND status = ? AND updated_at = ?`,
		formatFixedTime(now), a.CaseID, ReportActionPending, a.UpdatedAt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FinishReportAction sets a claimed case's status (pending to retry later,
// done, or needs_review) and last error.
func (s *Store) FinishReportAction(ctx context.Context, caseID, status, lastErr string) error {
	if len(lastErr) > 200 {
		lastErr = lastErr[:200]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE seller_report_actions SET status = ?, last_error = ? WHERE case_id = ? AND status = ?`, status, lastErr, caseID, ReportActionPending)
	return err
}
