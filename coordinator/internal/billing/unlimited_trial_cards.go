package billing

import (
	"context"
	"database/sql"
	"time"
)

// Trial cards (SPEC-005 I.11): each card that had the $1 trial is copied to a
// Stripe Radar list, whose rule refuses the card before it is charged again,
// and a refused card is remembered so Console can say why.

// UnlimitedTrialCardRefusalTTL is how long /me reports a refused trial card. It
// outlives a Checkout session, so a buyer who comes back from one sees it.
const UnlimitedTrialCardRefusalTTL = time.Hour

const unlimitedTrialCardRefusalsSchema = `
CREATE TABLE IF NOT EXISTS unlimited_trial_card_refusals (
    account_id TEXT PRIMARY KEY,
    stripe_charge_id TEXT NOT NULL,
    refused_at_ms INTEGER NOT NULL
);
`

// ensureUnlimitedTrialCards adds the refusal table and three columns of
// unlimited_trial_fingerprints: radar_list_id, the Radar list a card was copied
// to (empty = none yet), and radar_refused_list_id and radar_refused_ms, the
// list Stripe last refused it for and when. Older binaries ignore them.
func (s *Store) ensureUnlimitedTrialCards(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, unlimitedTrialCardRefusalsSchema); err != nil {
		return uErr("trial card schema", err)
	}
	for _, col := range []struct{ name, ddl string }{
		{"radar_list_id", `ALTER TABLE unlimited_trial_fingerprints ADD COLUMN radar_list_id TEXT NOT NULL DEFAULT ''`},
		{"radar_refused_list_id", `ALTER TABLE unlimited_trial_fingerprints ADD COLUMN radar_refused_list_id TEXT NOT NULL DEFAULT ''`},
		{"radar_refused_ms", `ALTER TABLE unlimited_trial_fingerprints ADD COLUMN radar_refused_ms INTEGER NOT NULL DEFAULT 0`},
	} {
		if has, err := s.columnExists(ctx, "unlimited_trial_fingerprints", col.name); err != nil {
			return err
		} else if has {
			continue
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			has, err := hasRow(ctx, conn, "chk "+col.name, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('unlimited_trial_fingerprints') WHERE name=?)`, col.name)
			if err != nil || has {
				return err
			}
			return txExec(ctx, conn, "add "+col.name, col.ddl)
		}); err != nil {
			return err
		}
	}
	return nil
}

// UnlistedUnlimitedTrialCards returns fingerprints of cards that had a trial
// and are not on Radar list listID yet, oldest first. A card Stripe refused for
// that list after refusedBefore is left out, so it never holds back the others.
func (s *Store) UnlistedUnlimitedTrialCards(ctx context.Context, listID string, refusedBefore time.Time, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT card_fingerprint FROM unlimited_trial_fingerprints WHERE card_fingerprint<>'' AND radar_list_id<>?1 AND NOT (radar_refused_list_id=?1 AND radar_refused_ms>?2) ORDER BY radar_refused_ms, created_at_utc, account_id LIMIT ?3`, listID, refusedBefore.UnixMilli(), limit)
	if err != nil {
		return nil, uErr("unlisted trial cards", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, uErr("unlisted trial cards", err)
		}
		out = append(out, fp)
	}
	if err := rows.Err(); err != nil {
		return nil, uErr("unlisted trial cards", err)
	}
	return out, nil
}

// MarkUnlimitedTrialCardListed records that a card is on Radar list listID.
func (s *Store) MarkUnlimitedTrialCardListed(ctx context.Context, listID, fingerprint string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return txExec(ctx, conn, "mark trial card listed", `UPDATE unlimited_trial_fingerprints SET radar_list_id=?, radar_refused_list_id='', radar_refused_ms=0 WHERE card_fingerprint=? AND card_fingerprint<>''`, listID, fingerprint)
	})
}

// MarkUnlimitedTrialCardUnlistable records that Stripe refused to put a card
// on Radar list listID.
func (s *Store) MarkUnlimitedTrialCardUnlistable(ctx context.Context, listID, fingerprint string, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return txExec(ctx, conn, "mark trial card unlistable", `UPDATE unlimited_trial_fingerprints SET radar_refused_list_id=?, radar_refused_ms=? WHERE card_fingerprint=? AND card_fingerprint<>''`, listID, now.UnixMilli(), fingerprint)
	})
}

// RecordUnlimitedTrialCardRefused remembers that the account of a Stripe
// customer tried the trial with a card another account already used for it. It
// reports false, and writes nothing, for an unknown customer or a card that
// had no trial elsewhere. A replayed or older refusal never replaces a newer
// one.
func (s *Store) RecordUnlimitedTrialCardRefused(ctx context.Context, customerID, fingerprint, chargeID string, at time.Time) (bool, error) {
	customerID, fingerprint = unlimTrim(customerID), unlimTrim(fingerprint)
	if customerID == "" || fingerprint == "" {
		return false, nil
	}
	recorded := false
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var accountID string
		err := conn.QueryRowContext(ctx, `SELECT account_id FROM prepaid_stripe_customers WHERE stripe_customer_id=?`, customerID).Scan(&accountID)
		if unlimNoRows(err) {
			return nil
		}
		if err != nil {
			return uErr("refused trial customer", err)
		}
		used, err := checkTrialConflictsTx(ctx, conn, accountID, "", fingerprint)
		if err != nil || !used {
			return err
		}
		recorded = true
		return txExec(ctx, conn, "record refused trial card", `INSERT INTO unlimited_trial_card_refusals (account_id,stripe_charge_id,refused_at_ms) VALUES (?,?,?)
ON CONFLICT(account_id) DO UPDATE SET stripe_charge_id=excluded.stripe_charge_id, refused_at_ms=excluded.refused_at_ms WHERE excluded.refused_at_ms>refused_at_ms`, accountID, unlimTrim(chargeID), at.UnixMilli())
	})
	if err != nil {
		return false, err
	}
	return recorded, nil
}

// unlimitedTrialCardRefusedUTC returns when the account's last trial card was
// refused, or "" when that is older than UnlimitedTrialCardRefusalTTL or was
// before sinceMs. Both sinceMs and the refusal are Stripe's times.
func unlimitedTrialCardRefusedUTC(ctx context.Context, q allowanceDB, accountID string, now time.Time, sinceMs int64) (string, error) {
	var ms int64
	err := q.QueryRowContext(ctx, `SELECT refused_at_ms FROM unlimited_trial_card_refusals WHERE account_id=? AND refused_at_ms>? AND refused_at_ms>=?`, accountID, now.Add(-UnlimitedTrialCardRefusalTTL).UnixMilli(), sinceMs).Scan(&ms)
	if unlimNoRows(err) {
		return "", nil
	}
	if err != nil {
		return "", uErr("refused trial card", err)
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339), nil
}
