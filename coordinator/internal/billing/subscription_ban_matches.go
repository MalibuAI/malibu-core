package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Subscription ban matching (SPEC-005 §2.1k items 8-12), off unless
// prepaid.subscription_ban_matching_enabled is true.

const (
	banSignalCard   = "card"
	banSignalSignIn = "sign_in" // HMAC hashes from gateway; coordinator cannot reverse

	// SubscriptionBanMaxSignInHashes bounds the hashes of one account.
	SubscriptionBanMaxSignInHashes = 32
)

var signInHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// subscriptionBanMatchSchema keeps active ban signals (surviving account
// closure, dropped on release) and append-only, single-release matches. No row
// in subscription_ban_matching means off.
const subscriptionBanMatchSchema = `
CREATE TABLE IF NOT EXISTS subscription_ban_matching (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS subscription_ban_signals (
    ban_id INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('card','sign_in')),
    value TEXT NOT NULL CHECK(value <> ''),
    radar_list_id TEXT NOT NULL DEFAULT '',
    radar_refused_list_id TEXT NOT NULL DEFAULT '',
    radar_refused_ms INTEGER NOT NULL DEFAULT 0,
    created_at_utc TEXT NOT NULL,
    PRIMARY KEY (ban_id, kind, value)
);
CREATE INDEX IF NOT EXISTS idx_subscription_ban_signals_value ON subscription_ban_signals(kind, value);
CREATE TABLE IF NOT EXISTS subscription_ban_matches (
    ban_id INTEGER NOT NULL,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    kind TEXT NOT NULL CHECK(kind IN ('card','sign_in')),
    matched_at_utc TEXT NOT NULL,
    released_at_utc TEXT NOT NULL DEFAULT '',
    release_note TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (ban_id, account_id)
);
CREATE INDEX IF NOT EXISTS idx_subscription_ban_matches_account ON subscription_ban_matches(account_id) WHERE released_at_utc = '';
CREATE INDEX IF NOT EXISTS idx_subscription_ban_matches_account_all ON subscription_ban_matches(account_id, matched_at_utc DESC);
CREATE TRIGGER IF NOT EXISTS subscription_ban_matches_no_delete
BEFORE DELETE ON subscription_ban_matches BEGIN SELECT RAISE(ABORT, 'subscription_ban_matches is append-only'); END;
CREATE TRIGGER IF NOT EXISTS subscription_ban_matches_no_replace
BEFORE INSERT ON subscription_ban_matches
WHEN EXISTS (SELECT 1 FROM subscription_ban_matches WHERE ban_id = NEW.ban_id AND account_id = NEW.account_id)
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER IF NOT EXISTS subscription_ban_matches_release_once
BEFORE UPDATE ON subscription_ban_matches
WHEN OLD.released_at_utc <> '' OR NEW.released_at_utc = '' OR NEW.ban_id <> OLD.ban_id OR NEW.account_id <> OLD.account_id
  OR NEW.kind <> OLD.kind OR NEW.matched_at_utc <> OLD.matched_at_utc
BEGIN SELECT RAISE(ABORT, 'subscription_ban_matches rows only change by one release'); END;
CREATE INDEX IF NOT EXISTS idx_prepaid_stripe_payments_card_fp ON prepaid_stripe_payments(card_fingerprint) WHERE card_fingerprint <> '';
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_card_fp ON unlimited_subscription_invoices(card_fingerprint) WHERE card_fingerprint <> '';
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_account ON unlimited_subscription_invoices(account_id);
CREATE INDEX IF NOT EXISTS idx_pass_sub_invoices_card_fp ON pass_subscription_invoices(card_fingerprint) WHERE card_fingerprint <> '';
CREATE INDEX IF NOT EXISTS idx_pass_sub_invoices_account ON pass_subscription_invoices(account_id);
`

func (s *Store) ensureSubscriptionBanMatchTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, subscriptionBanMatchSchema); err != nil {
		return fmt.Errorf("subscription ban match schema: %w", err)
	}
	for _, col := range []struct{ name, ddl string }{
		{"radar_refused_list_id", `ALTER TABLE subscription_ban_signals ADD COLUMN radar_refused_list_id TEXT NOT NULL DEFAULT ''`},
		{"radar_refused_ms", `ALTER TABLE subscription_ban_signals ADD COLUMN radar_refused_ms INTEGER NOT NULL DEFAULT 0`},
	} {
		if has, err := s.columnExists(ctx, "subscription_ban_signals", col.name); err != nil {
			return err
		} else if has {
			continue
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			has, err := hasRow(ctx, conn, "chk "+col.name, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('subscription_ban_signals') WHERE name=?)`, col.name)
			if err != nil || has {
				return err
			}
			return txExec(ctx, conn, "add "+col.name, col.ddl)
		}); err != nil {
			return err
		}
	}
	return s.ensurePlanLockMatchTables(ctx)
}

const banMatchingOnSQL = `EXISTS (SELECT 1 FROM subscription_ban_matching WHERE id = 1 AND enabled = 1)`

// activeBanMatchSQL is every unreleased match with an active ban. Matches come
// first and bans by their id: the callers add an account, which has few matches.
const activeBanMatchSQL = `SELECT 1 FROM subscription_ban_matches m CROSS JOIN subscription_bans b NOT INDEXED ON b.id = m.ban_id
 WHERE m.released_at_utc = '' AND b.released_at_utc = ''`
const subscriptionBanMatchedSQL = `SELECT ` + banMatchingOnSQL + ` AND EXISTS(` + activeBanMatchSQL + ` AND m.account_id = ?)`

func banMatchingOnQ(ctx context.Context, q allowanceDB) (bool, error) {
	return hasRow(ctx, q, "subscription ban matching", `SELECT `+banMatchingOnSQL)
}

// SetSubscriptionBanMatching applies prepaid.subscription_ban_matching_enabled.
func (s *Store) SetSubscriptionBanMatching(ctx context.Context, enabled bool, now time.Time) error {
	at := now.UTC().Format(time.RFC3339Nano)
	if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := txExec(ctx, conn, "set subscription ban matching", `
INSERT INTO subscription_ban_matching (id, enabled, updated_at_utc) VALUES (1, ?1, ?2)
ON CONFLICT(id) DO UPDATE SET enabled = ?1, updated_at_utc = ?2 WHERE enabled <> ?1`, enabled, at); err != nil {
			return err
		}
		if !enabled {
			return dropUnusedBanSignalsTx(ctx, conn)
		}
		return nil
	}); err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	return s.refreshAllMatches(ctx, now)
}

func (s *Store) refreshAllMatches(ctx context.Context, now time.Time) error {
	at := now.UTC().Format(time.RFC3339Nano)
	banned, err := bannedAccountsQ(ctx, s.db)
	if err != nil {
		return err
	}
	for _, a := range banned {
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			if err := refreshBanCardsTx(ctx, conn, a, at); err != nil {
				return err
			}
			return refreshBanLockMatchesForAccountTx(ctx, conn, a, now)
		}); err != nil {
			return err
		}
	}
	locked, err := lockedAccountsQ(ctx, s.db)
	if err != nil {
		return err
	}
	for _, a := range locked {
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			return refreshPlanLockMatchesForAccountTx(ctx, conn, a, now)
		}); err != nil {
			return err
		}
	}
	return nil
}

func bannedAccountsQ(ctx context.Context, q allowanceDB) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT account_id FROM subscription_bans WHERE released_at_utc = ''`)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: accounts: %w", err)
	}
	return scanStrings(rows)
}

// dropUnusedBanSignalsTx drops every signal while matching is off, except a card
// that is on a Radar list: it goes once it is off that list (ForgetReleasedCard).
func dropUnusedBanSignalsTx(ctx context.Context, conn *sql.Conn) error {
	if err := dropPlanLockSignalsTx(ctx, conn); err != nil {
		return err
	}
	return txExec(ctx, conn, "drop unused ban signals", `DELETE FROM subscription_ban_signals WHERE radar_list_id = '' AND NOT `+banMatchingOnSQL)
}

// cardUseTables record which account used which card fingerprint.
var cardUseTables = []string{
	"account_card_fingerprints", "unlimited_trial_fingerprints", "pass_card_fingerprints",
	"prepaid_stripe_payments", "unlimited_subscription_invoices", "pass_subscription_invoices",
}

// SubscriptionBanMatch links an account to another account's ban.
type SubscriptionBanMatch struct {
	BanID           int64  `json:"refusal_id"`
	BannedAccountID string `json:"refused_account_id"`
	AccountID       string `json:"account_id"`
	Kind            string `json:"kind"` // card or sign_in
	MatchedAtUTC    string `json:"matched_at_utc"`
	ReleasedAtUTC   string `json:"released_at_utc,omitempty"`
	ReleaseNote     string `json:"release_note,omitempty"`
	// RunningPlans are the plans that run on AccountID. The one that the ban
	// stopped does not renew there either; an operator decides about another.
	RunningPlans []string `json:"running_plans"`
}

// subscriptionBanMatchedQ reports an unreleased match with an active ban, while
// matching is on.
func subscriptionBanMatchedQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	return hasRow(ctx, q, "subscription ban match", subscriptionBanMatchedSQL, accountID)
}

// matchBanSignalTx matches the account with active bans holding the signal.
func matchBanSignalTx(ctx context.Context, conn *sql.Conn, accountID, kind, value, at string) error {
	return txExec(ctx, conn, "match subscription ban", `
INSERT OR IGNORE INTO subscription_ban_matches (ban_id, account_id, kind, matched_at_utc)
SELECT s.ban_id, ?1, s.kind, ?4 FROM subscription_ban_signals s JOIN subscription_bans b ON b.id = s.ban_id
 WHERE s.kind = ?2 AND s.value = ?3 AND b.released_at_utc = '' AND b.account_id <> ?1`, accountID, kind, value, at)
}

func activeBanIDQ(ctx context.Context, q allowanceDB, accountID string) (id int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT id FROM subscription_bans WHERE account_id = ? AND released_at_utc = ''`, accountID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// refreshBanCardsTx records the banned account's cards and matches other users.
func refreshBanCardsTx(ctx context.Context, conn *sql.Conn, accountID, at string) error {
	if on, err := banMatchingOnQ(ctx, conn); err != nil || !on {
		return err
	}
	banID, err := activeBanIDQ(ctx, conn, accountID)
	if err != nil || banID == 0 {
		return err
	}
	for _, t := range cardUseTables {
		if err := txExec(ctx, conn, "remember banned card", `
INSERT OR IGNORE INTO subscription_ban_signals (ban_id, kind, value, created_at_utc)
SELECT ?1, 'card', card_fingerprint, ?3 FROM `+t+` WHERE account_id = ?2 AND card_fingerprint <> ''`, banID, accountID, at); err != nil {
			return err
		}
	}
	for _, t := range cardUseTables {
		if err := txExec(ctx, conn, "match banned card", `
INSERT OR IGNORE INTO subscription_ban_matches (ban_id, account_id, kind, matched_at_utc)
SELECT s.ban_id, u.account_id, 'card', ?3 FROM subscription_ban_signals s JOIN `+t+` u ON u.card_fingerprint = s.value AND u.card_fingerprint <> ''
 WHERE s.ban_id = ?1 AND s.kind = 'card' AND u.account_id NOT IN ('', ?2)`, banID, accountID, at); err != nil {
			return err
		}
	}
	return nil
}

// RefreshSubscriptionBans repeats refreshBanCardsTx for every active ban, for
// the cards used since, and locks the plans of matched accounts. While matching is off it only drops what is left.
func (s *Store) RefreshSubscriptionBans(ctx context.Context, now time.Time) error {
	if on, err := banMatchingOnQ(ctx, s.db); err != nil {
		return err
	} else if !on {
		return s.withImmediateTx(ctx, func(conn *sql.Conn) error { return dropUnusedBanSignalsTx(ctx, conn) })
	}
	return s.refreshAllMatches(ctx, now)
}

func scanStrings(rows *sql.Rows) ([]string, error) {
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ParseSignInHashes reads the comma-separated hashes the gateway sends.
func ParseSignInHashes(raw string) ([]string, error) {
	if raw = strings.TrimSpace(raw); raw == "" {
		return nil, nil
	}
	hashes := strings.Split(raw, ",")
	if len(hashes) > SubscriptionBanMaxSignInHashes || slices.ContainsFunc(hashes, func(h string) bool { return !signInHashPattern.MatchString(h) }) {
		return nil, ErrPlanInvalidInput
	}
	return hashes, nil
}

// NoteSubscriptionSignIns records a banned account's sign-ins or matches others.
func (s *Store) NoteSubscriptionSignIns(ctx context.Context, accountID, rawHashes string, now time.Time) error {
	if on, err := banMatchingOnQ(ctx, s.db); err != nil || !on {
		return err
	}
	hashes, err := ParseSignInHashes(rawHashes)
	if err != nil {
		return err
	}
	return s.noteBanSignals(ctx, accountID, banSignalSignIn, hashes, now)
}

// NoteSubscriptionCard matches the account against active bans using this card.
func (s *Store) NoteSubscriptionCard(ctx context.Context, accountID, fingerprint string, now time.Time) error {
	return s.noteBanSignals(ctx, accountID, banSignalCard, []string{fingerprint}, now)
}

func (s *Store) noteBanSignals(ctx context.Context, accountID, kind string, values []string, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return ErrPlanInvalidInput
	}
	if on, err := banMatchingOnQ(ctx, s.db); err != nil || !on {
		return err
	}
	// Read first: nearly every call has nothing to write.
	ownBan, err := activeBanIDQ(ctx, s.db, accountID)
	if err != nil {
		return fmt.Errorf("subscription ban: %w", err)
	}
	var fresh []string
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		q, args := `SELECT EXISTS(SELECT 1 FROM subscription_ban_signals s JOIN subscription_bans b ON b.id = s.ban_id
 WHERE s.kind = ?1 AND s.value = ?2 AND b.released_at_utc = '' AND b.account_id <> ?3
   AND NOT EXISTS (SELECT 1 FROM subscription_ban_matches m WHERE m.ban_id = s.ban_id AND m.account_id = ?3))`, []any{kind, v, accountID}
		if ownBan != 0 {
			q, args = `SELECT NOT EXISTS(SELECT 1 FROM subscription_ban_signals WHERE ban_id = ?1 AND kind = ?2 AND value = ?3)`, []any{ownBan, kind, v}
		}
		need, err := hasRow(ctx, s.db, "subscription ban signal", q, args...)
		if err != nil {
			return err
		}
		if !need {
			if need, err = planLockSignalNewQ(ctx, s.db, accountID, kind, v, now); err != nil {
				return err
			}
		}
		if need {
			fresh = append(fresh, v)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	at := now.UTC().Format(time.RFC3339Nano)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if on, err := banMatchingOnQ(ctx, conn); err != nil || !on {
			return err
		}
		ownBan, err := activeBanIDQ(ctx, conn, accountID)
		if err != nil {
			return err
		}
		for _, v := range fresh {
			if err := notePlanLockSignalTx(ctx, conn, accountID, kind, v, now); err != nil {
				return err
			}
			if ownBan != 0 {
				if err := txExec(ctx, conn, "remember banned signal", `
INSERT OR IGNORE INTO subscription_ban_signals (ban_id, kind, value, created_at_utc) VALUES (?, ?, ?, ?)`, ownBan, kind, v, at); err != nil {
					return err
				}
				continue
			}
			if err := matchBanSignalTx(ctx, conn, accountID, kind, v, at); err != nil {
				return err
			}
		}
		if ownBan != 0 {
			return nil
		}
		return insertMatchLocksTx(ctx, conn, now, banLockCandidatesSQL)
	})
}

// BansWithoutSignIns lists the accounts of active bans, and of non-renewals that
// match other accounts, that have no sign-in yet, for the gateway to send them;
// none while matching is off.
func (s *Store) BansWithoutSignIns(ctx context.Context, limit int) ([]string, error) {
	accounts, _, err := s.BansWithoutSignInsBefore(ctx, 0, limit)
	return accounts, err
}

const bansWithoutSignInsBeforeSQL = `
SELECT MAX(pos) AS last, account_id FROM (
  SELECT 2 * b.id + 1 AS pos, b.account_id FROM subscription_bans b
   WHERE b.released_at_utc = '' AND NOT EXISTS (SELECT 1 FROM subscription_ban_signals s WHERE s.ban_id = b.id AND s.kind = 'sign_in')
  UNION ALL
  SELECT 2 * l.id, l.account_id FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_active
   WHERE ` + matchingLockSQL + ` AND NOT EXISTS (SELECT 1 FROM plan_lock_signals g WHERE g.lock_id = l.id AND g.kind = 'sign_in'))
 WHERE ` + banMatchingOnSQL + `
 GROUP BY account_id HAVING ?1 = 0 OR last < ?1
 ORDER BY last DESC LIMIT ?2`

// BansWithoutSignInsBefore lists up to limit accounts of BansWithoutSignIns, those
// below the cursor beforeID (all when it is 0). nextBeforeID is the cursor of the
// next page, non-zero when more may remain. Cursors number bans (odd) and
// non-renewals (even) in one order.
func (s *Store) BansWithoutSignInsBefore(ctx context.Context, beforeID int64, limit int) ([]string, int64, error) {
	if limit <= 0 {
		return nil, 0, nil
	}
	rows, err := s.db.QueryContext(ctx, bansWithoutSignInsBeforeSQL, beforeID, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("subscription ban: without sign-ins: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	var lastID int64
	for rows.Next() {
		var id int64
		var acct string
		if err := rows.Scan(&id, &acct); err != nil {
			return nil, 0, err
		}
		lastID = id
		out = append(out, acct)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var nextBefore int64
	if len(out) == limit {
		nextBefore = lastID
	}
	return out, nextBefore, nil
}

// ReleaseSubscriptionMatches lifts the account's matches with other accounts'
// bans and non-renewals, and the plan locks that came with them: an operator
// found that it belongs to someone else. The same bans and non-renewals never
// match it again. A ban or lock of the account itself stays.
func (s *Store) ReleaseSubscriptionMatches(ctx context.Context, accountID, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return false, ErrPlanInvalidInput
	}
	at := now.UTC().Format(time.RFC3339Nano)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, q := range []string{
			`UPDATE subscription_ban_matches SET released_at_utc = ?, release_note = ? WHERE account_id = ? AND released_at_utc = ''`,
			`UPDATE plan_renewal_locks SET released_at_utc = ?, release_note = ? WHERE account_id = ? AND released_at_utc = '' AND matched_ban_id + matched_lock_id > 0`,
		} {
			res, err := conn.ExecContext(ctx, q, at, note, accountID)
			if err != nil {
				return fmt.Errorf("subscription ban: release matches: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			changed = changed || n > 0
		}
		return nil
	})
	return changed && err == nil, err
}

// listSubscriptionMatches lists the matches of the account with other bans, and
// of other accounts with its bans, newest first.
func (s *Store) listSubscriptionMatches(ctx context.Context, accountID string, now time.Time) ([]SubscriptionBanMatch, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT m.ban_id, b.account_id, m.account_id, m.kind, m.matched_at_utc, m.released_at_utc, m.release_note
  FROM subscription_ban_matches m JOIN subscription_bans b ON b.id = m.ban_id
 WHERE m.account_id = ?1 OR m.ban_id IN (SELECT id FROM subscription_bans WHERE account_id = ?1)
 ORDER BY m.matched_at_utc DESC, m.ban_id DESC LIMIT ?2`, accountID, subscriptionBanMaxRows)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: matches: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []SubscriptionBanMatch{}
	for rows.Next() {
		var m SubscriptionBanMatch
		if err := rows.Scan(&m.BanID, &m.BannedAccountID, &m.AccountID, &m.Kind, &m.MatchedAtUTC, &m.ReleasedAtUTC, &m.ReleaseNote); err != nil {
			return nil, fmt.Errorf("subscription ban: scan match: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close() // before the next queries
	for i := range out {
		if out[i].RunningPlans, err = matchedRunningPlansQ(ctx, s.db, out[i].AccountID, now); err != nil {
			return nil, err
		}
	}
	return out, nil
}
