package sellermarket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// OfferStatusReported marks an offer whose key was reported stolen or is on
// the deny list (SPEC-056 R008/R009). Only an operator clears it, by removing
// the deny-list entry; the seller then lists a fresh offer.
const OfferStatusReported = "system:reported"

// ErrCredentialReported refuses a key on the seller credential deny list.
var ErrCredentialReported = errors.New("seller credential reported")

// ErrDenyEntryNotFound means no active deny-list entry has that fingerprint.
var ErrDenyEntryNotFound = errors.New("seller deny-list entry not found")

// ErrReportedOfferExists refuses a re-listing while the stopped
// system:reported offer for the same key and model still exists; the seller
// deletes it first.
var ErrReportedOfferExists = errors.New("seller reported offer exists")

// Deny-list sources. Sellers never see which one listed a key.
const (
	DenySourceReport = "report"
	DenySourceImport = "import"
)

// denySchema is created at open, outside storeMigrations, so it never
// bumps user_version and older images still open the shared seller DB. It
// stores fingerprints only, never a plaintext key.
const denySchema = `
CREATE TABLE IF NOT EXISTS seller_credential_denylist (
	key_fingerprint TEXT NOT NULL PRIMARY KEY,
	source TEXT NOT NULL,
	created_at TEXT NOT NULL,
	removed_at TEXT NOT NULL DEFAULT '',
	removed_reason TEXT NOT NULL DEFAULT ''
);`

// DenyEntry is an operator view of a deny-list row.
type DenyEntry struct {
	KeyFingerprint string `json:"key_fingerprint"`
	Source         string `json:"source"`
	CreatedAt      string `json:"created_at"`
	RemovedAt      string `json:"removed_at,omitempty"`
	RemovedReason  string `json:"removed_reason,omitempty"`
}

// IsDenied reports whether fp is on the active deny list.
func (s *Store) IsDenied(ctx context.Context, fp string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_credential_denylist WHERE key_fingerprint = ? AND removed_at = ''`, fp).Scan(&n)
	return n > 0, err
}

// stopOffersTx marks every not-yet-reported offer with fp reported and
// returns the distinct sellers that held one. Offers already stopped match
// nothing, so a second report of the same key (say, under another
// provider_id) never opens new cases.
func stopOffersTx(ctx context.Context, conn *sql.Conn, fp string, now time.Time) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `
UPDATE seller_offers SET status = ?1, updated_at = ?2
WHERE key_fingerprint = ?3 AND status != ?1
RETURNING seller_account_id`, OfferStatusReported, formatFixedTime(now), fp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []string
	for rows.Next() {
		var sa string
		if err := rows.Scan(&sa); err != nil {
			return nil, err
		}
		if !seen[sa] {
			seen[sa] = true
			out = append(out, sa)
		}
	}
	return out, rows.Err()
}

func denyTx(ctx context.Context, conn *sql.Conn, fp, source string, now time.Time) error {
	_, err := conn.ExecContext(ctx, `
INSERT INTO seller_credential_denylist (key_fingerprint, source, created_at) VALUES (?1, ?2, ?3)
ON CONFLICT(key_fingerprint) DO UPDATE SET source = excluded.source, created_at = excluded.created_at, removed_at = '', removed_reason = ''
WHERE seller_credential_denylist.removed_at != ''`, fp, source, formatFixedTime(now))
	return err
}

// ImportDenied deny-lists operator-imported fingerprints of known leaked keys
// and stops any offers that hold them (no automatic freeze). It returns how
// many sellers had offers stopped, summed over the fingerprints.
func (s *Store) ImportDenied(ctx context.Context, fps []string, now time.Time) (stoppedSellers int, err error) {
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, fp := range fps {
			if err := denyTx(ctx, conn, fp, DenySourceImport, now); err != nil {
				return err
			}
			sellers, err := stopOffersTx(ctx, conn, fp, now)
			if err != nil {
				return err
			}
			stoppedSellers += len(sellers)
		}
		return nil
	})
	return stoppedSellers, err
}

// RemoveDenied lifts fp from the deny list with a recorded reason. The report
// report history added with the R009 report route lives apart from this row.
// Stopped offers stay stopped; the seller deletes one and lists the key again.
func (s *Store) RemoveDenied(ctx context.Context, fp, reason string, now time.Time) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return fmt.Errorf("%w: removal reason is required (at most 500 bytes)", ErrInvalidOffer)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE seller_credential_denylist SET removed_at = ?, removed_reason = ? WHERE key_fingerprint = ? AND removed_at = ''`, formatFixedTime(now), reason, fp)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrDenyEntryNotFound
	}
	return nil
}

// ListDenied returns deny-list rows, newest first (operator view).
func (s *Store) ListDenied(ctx context.Context, limit int) ([]DenyEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key_fingerprint, source, created_at, removed_at, removed_reason FROM seller_credential_denylist ORDER BY created_at DESC LIMIT ?`, clampList(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DenyEntry{}
	for rows.Next() {
		var d DenyEntry
		if err := rows.Scan(&d.KeyFingerprint, &d.Source, &d.CreatedAt, &d.RemovedAt, &d.RemovedReason); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func clampList(limit int) int {
	if limit <= 0 || limit > 500 {
		return 500
	}
	return limit
}
