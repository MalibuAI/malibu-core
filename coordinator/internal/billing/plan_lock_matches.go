package billing

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Plan locks on matched accounts (SPEC-005 §2.1k item 14). While subscription
// ban matching is on, a plan that Malibu stops on one account also stops on the
// customer's other accounts, always at the end of the paid period:
//
//   - A ban stopped the plan: every account matched with the ban
//     (subscription_ban_matches) on which that plan runs gets a lock of it.
//     Its other plan runs on, and an operator decides about it.
//   - An operator only chose not to renew the plan, without a ban: every other
//     account with the same card or sign-in gets a lock of that plan, whether
//     or not it runs. It can still have the other plan.
//
// The lock is an operator lock with matched_ban_id or matched_lock_id set, so
// everything that stops, refuses or emails about a locked plan covers it. It is
// written before Stripe is called, and the next pass of unfinished stops turns
// the renewal off. A cause never locks the same plan of an account twice, also
// not after an operator released it.

// lockCountsSQL leaves out the locks of matched accounts while matching is off.
// Its columns are those of the innermost plan_renewal_locks in the query.
const lockCountsSQL = `(matched_ban_id + matched_lock_id = 0 OR ` + banMatchingOnSQL + `)`

// matchingLockSQL is an active non-renewal without a ban, decided by an operator
// for this account: the only kind of lock that matches other accounts. Nobody
// decided a lock of the nonstop rule, so it stays on its own account.
const matchingLockSQL = `l.released_at_utc = '' AND l.source = 'operator' AND l.ban_id = 0 AND l.matched_ban_id = 0 AND l.matched_lock_id = 0
   AND NOT ` + nonstopLockSQL + `l.id)`

const planLockMatchSchema = `
CREATE TABLE IF NOT EXISTS plan_lock_signals (
    lock_id INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('card','sign_in')),
    value TEXT NOT NULL CHECK(value <> ''),
    created_at_utc TEXT NOT NULL,
    PRIMARY KEY (lock_id, kind, value)
);
CREATE INDEX IF NOT EXISTS idx_plan_lock_signals_value ON plan_lock_signals(kind, value);
CREATE TABLE IF NOT EXISTS plan_stopped_subscriptions (
    stripe_subscription_id TEXT NOT NULL PRIMARY KEY CHECK(stripe_subscription_id <> ''),
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    plan TEXT NOT NULL CHECK(plan IN ('unlimited','pass')),
    stopped_at_utc TEXT NOT NULL
);`

// planLockCauseSchema adds the cause to plan_renewal_locks. One account can then
// have a lock of its own and one of each cause on the same plan, and releasing
// one leaves the others. The names stay, so an older coordinator that starts on
// this database does not put its own index and triggers back.
const planLockCauseSchema = `
ALTER TABLE plan_renewal_locks ADD COLUMN matched_ban_id INTEGER NOT NULL DEFAULT 0 CHECK(matched_ban_id >= 0);
ALTER TABLE plan_renewal_locks ADD COLUMN matched_lock_id INTEGER NOT NULL DEFAULT 0 CHECK(matched_lock_id >= 0);
DROP INDEX idx_plan_renewal_locks_operator;
CREATE UNIQUE INDEX idx_plan_renewal_locks_operator ON plan_renewal_locks(account_id, plan, mode, matched_ban_id, matched_lock_id) WHERE released_at_utc = '' AND source = 'operator';
CREATE INDEX idx_plan_renewal_locks_matched_lock ON plan_renewal_locks(matched_lock_id) WHERE matched_lock_id > 0;
CREATE INDEX idx_plan_renewal_locks_matched_ban ON plan_renewal_locks(matched_ban_id) WHERE matched_ban_id > 0;
DROP TRIGGER plan_renewal_locks_no_replace;
CREATE TRIGGER plan_renewal_locks_no_replace
BEFORE INSERT ON plan_renewal_locks BEGIN
  SELECT RAISE(ABORT, 'plan_renewal_locks is append-only') WHERE EXISTS (SELECT 1 FROM plan_renewal_locks WHERE id = NEW.id);
  SELECT RAISE(IGNORE) WHERE NEW.released_at_utc = '' AND EXISTS (SELECT 1 FROM plan_renewal_locks
   WHERE released_at_utc = '' AND source = 'operator' AND NEW.source = 'operator' AND account_id = NEW.account_id AND plan = NEW.plan AND mode = NEW.mode
     AND matched_ban_id = NEW.matched_ban_id AND matched_lock_id = NEW.matched_lock_id);
  SELECT RAISE(IGNORE) WHERE NEW.released_at_utc = '' AND EXISTS (SELECT 1 FROM plan_renewal_locks
   WHERE released_at_utc = '' AND source = 'automatic' AND NEW.source = 'automatic' AND stripe_subscription_id = NEW.stripe_subscription_id);
END;
CREATE TRIGGER plan_renewal_locks_cause
BEFORE UPDATE ON plan_renewal_locks WHEN NEW.matched_ban_id <> OLD.matched_ban_id OR NEW.matched_lock_id <> OLD.matched_lock_id
BEGIN SELECT RAISE(ABORT, 'plan_renewal_locks rows only change by one release'); END;`

func (s *Store) ensurePlanLockMatchTables(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := txExec(ctx, conn, "plan lock match schema", planLockMatchSchema); err != nil {
			return err
		}
		has, err := hasRow(ctx, conn, "plan lock cause", `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plan_renewal_locks') WHERE name = 'matched_lock_id')`)
		if err != nil || has {
			return err
		}
		return txExec(ctx, conn, "plan lock cause", planLockCauseSchema)
	})
}

// banLockKindSQL leaves out a lock k of the nonstop rule whose Pass does not run
// any more when the ban came: the ban did not stop that Pass, the rule did.
const banLockKindSQL = `NOT EXISTS (SELECT 1 FROM pass_nonstop_non_renewals nn WHERE nn.lock_id > 0 AND nn.lock_id = k.id
      AND NOT EXISTS (SELECT 1 FROM pass_subscriptions kp WHERE kp.stripe_subscription_id = nn.stripe_subscription_id 
        AND (kp.status IN (` + passLiveStatusSQL + `) OR kp.canceled_at_ms >= (SELECT CAST(strftime('%s', kb.banned_at_utc) AS INTEGER) * 1000 FROM subscription_bans kb WHERE kb.id = b.id))))`

// Candidates for a lock: account_id, plan, ban_id, lock_id.
// Non-renewal candidates intentionally do not exclude already-banned accounts:
// the ban takes precedence while active, and the non-renewal lock persists if
// the ban is later lifted.
const (
	// subscription_bans comes first via idx_subscription_bans_active so the
	// append-only subscription_ban_matches table is never scanned without stats.
	banLockCandidatesSQL = `
SELECT m.account_id, k.plan, m.ban_id, 0 AS lock_id
  FROM subscription_bans b INDEXED BY idx_subscription_bans_active
  CROSS JOIN plan_renewal_locks k INDEXED BY idx_plan_renewal_locks_operator
    ON k.account_id = b.account_id AND k.released_at_utc = '' AND k.source = 'operator' AND k.matched_ban_id = 0 AND k.matched_lock_id = 0 AND ` + banLockKindSQL + `
  CROSS JOIN subscription_ban_matches m
    ON m.ban_id = b.id AND m.released_at_utc = ''
 WHERE b.released_at_utc = ''
   AND NOT EXISTS (SELECT 1 FROM subscription_bans ob WHERE ob.account_id = m.account_id AND ob.released_at_utc = '')`
	// banLockCandidatesForAccountSQL scopes ban matching to one banned account (?3).
	banLockCandidatesForAccountSQL = `
SELECT m.account_id, k.plan, m.ban_id, 0 AS lock_id
  FROM subscription_bans b INDEXED BY idx_subscription_bans_active
  CROSS JOIN plan_renewal_locks k INDEXED BY idx_plan_renewal_locks_operator
    ON k.account_id = b.account_id AND k.released_at_utc = '' AND k.source = 'operator' AND k.matched_ban_id = 0 AND k.matched_lock_id = 0 AND ` + banLockKindSQL + `
  CROSS JOIN subscription_ban_matches m
    ON m.ban_id = b.id AND m.released_at_utc = ''
 WHERE b.account_id = ?3 AND b.released_at_utc = ''
   AND NOT EXISTS (SELECT 1 FROM subscription_bans ob WHERE ob.account_id = m.account_id AND ob.released_at_utc = '')`
	// ?3 is the account, ?4 the kind and ?5 the value of what it just used.
	signalLockCandidatesSQL = `
SELECT ?3 AS account_id, l.plan, 0 AS ban_id, l.id AS lock_id
  FROM plan_lock_signals g JOIN plan_renewal_locks l ON l.id = g.lock_id
 WHERE g.kind = ?4 AND g.value = ?5 AND l.account_id <> ?3 AND ` + matchingLockSQL
)

// cardLockCandidatesForAccountSQL finds other accounts that used a card of an
// active non-renewal lock belonging to account ?3 (table t). The join order is
// pinned so skewed statistics never scan card-use table t first.
func cardLockCandidatesForAccountSQL(t string) string {
	return `
SELECT u.account_id, l.plan, 0 AS ban_id, l.id AS lock_id
  FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_operator
  CROSS JOIN plan_lock_signals g ON g.lock_id = l.id AND g.kind = 'card'
  CROSS JOIN ` + t + ` u ON u.card_fingerprint = g.value AND u.card_fingerprint <> ''
 WHERE l.account_id = ?3 AND u.account_id NOT IN ('', l.account_id) AND ` + matchingLockSQL
}

// rememberCardOfPlanLockSQL records card fingerprints used by account ?1 for
// its active non-renewal locks.
func rememberCardOfPlanLockSQL(t string) string {
	return `
INSERT OR IGNORE INTO plan_lock_signals (lock_id, kind, value, created_at_utc)
SELECT l.id, 'card', u.card_fingerprint, ?2
  FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_operator
  CROSS JOIN ` + t + ` u ON u.account_id = l.account_id
 WHERE l.account_id = ?1 AND u.card_fingerprint <> '' AND ` + matchingLockSQL
}

// newMatchLocksSQL are the candidates that their cause has not locked before. A
// ban locks only a plan that runs, since the match already refuses a new one.
// ?1 is the time of the lock and ?2 the same in ms.
func newMatchLocksSQL(candidates string) string {
	return `
SELECT account_id, plan, 'operator', 'period_end', COALESCE(sub, ''),
       CASE WHEN ban_id > 0 THEN 'matched with subscription ban ' || ban_id ELSE 'matched with plan non-renewal ' || lock_id END, ?1, ban_id, lock_id
  FROM (SELECT DISTINCT c.*, CASE c.plan
          WHEN 'pass' THEN (SELECT stripe_subscription_id FROM pass_subscriptions x WHERE x.account_id = c.account_id AND x.status IN (` + passLiveStatusSQL + `) ORDER BY x.id DESC LIMIT 1)
          ELSE (SELECT stripe_subscription_id FROM unlimited_subscriptions x WHERE x.account_id = c.account_id AND x.status IN (` + unlimitedLiveStatusSQL + `) AND x.status <> 'incomplete' ORDER BY x.id DESC LIMIT 1)
        END AS sub FROM (` + candidates + `) c) n
 WHERE NOT EXISTS (SELECT 1 FROM plan_renewal_locks o
        WHERE o.account_id = n.account_id AND o.plan = n.plan AND o.matched_ban_id = n.ban_id AND o.matched_lock_id = n.lock_id)
   AND (lock_id > 0 OR sub IS NOT NULL OR (plan = 'unlimited' AND EXISTS (SELECT 1 FROM plan_fee_charges
        WHERE plan_fee_charges.account_id = n.account_id AND tier = 'unlimited' AND period_end_ms > ?2 AND ` + unrevokedFeeSQL + `)))`
}

func insertMatchLocksSQL(candidates string) string {
	return `
INSERT INTO plan_renewal_locks (account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc, matched_ban_id, matched_lock_id)` + newMatchLocksSQL(candidates)
}

func insertMatchLocksTx(ctx context.Context, conn *sql.Conn, now time.Time, candidates string, args ...any) error {
	return txExec(ctx, conn, "lock matched plans", insertMatchLocksSQL(candidates),
		append([]any{now.UTC().Format(time.RFC3339Nano), now.UTC().UnixMilli()}, args...)...)
}

// refreshBanLockMatchesForAccountTx locks matching plans for one banned account.
func refreshBanLockMatchesForAccountTx(ctx context.Context, conn *sql.Conn, accountID string, now time.Time) error {
	if on, err := banMatchingOnQ(ctx, conn); err != nil || !on {
		return err
	}
	return insertMatchLocksTx(ctx, conn, now, banLockCandidatesForAccountSQL, accountID)
}

// refreshPlanLockMatchesForAccountTx records cards of one account's active
// non-renewal locks and locks matching accounts. It returns early if matching
// is off or the account has no active non-renewal lock. Sign-ins are only known
// when an account requests a plan (see notePlanLockSignalTx).
func refreshPlanLockMatchesForAccountTx(ctx context.Context, conn *sql.Conn, accountID string, now time.Time) error {
	if on, err := banMatchingOnQ(ctx, conn); err != nil || !on {
		return err
	}
	has, err := hasRow(ctx, conn, "active matching lock", `
SELECT EXISTS(SELECT 1 FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_operator
 WHERE l.account_id = ?1 AND `+matchingLockSQL+`)`, accountID)
	if err != nil || !has {
		return err
	}
	at := now.UTC().Format(time.RFC3339Nano)
	for _, t := range cardUseTables {
		if err := txExec(ctx, conn, "remember card of a plan lock", rememberCardOfPlanLockSQL(t), accountID, at); err != nil {
			return err
		}
	}
	for _, t := range cardUseTables {
		if err := insertMatchLocksTx(ctx, conn, now, cardLockCandidatesForAccountSQL(t), accountID); err != nil {
			return err
		}
	}
	return nil
}

func lockedAccountsQ(ctx context.Context, q allowanceDB) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
SELECT DISTINCT l.account_id FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_active
 WHERE `+matchingLockSQL)
	if err != nil {
		return nil, fmt.Errorf("plan lock match: accounts: %w", err)
	}
	return scanStrings(rows)
}

const ownLockSignalSQL = `
SELECT l.id, ?2, ?3 FROM plan_renewal_locks l
 WHERE l.account_id = ?1 AND ` + matchingLockSQL + ` AND NOT EXISTS (SELECT 1 FROM plan_lock_signals g WHERE g.lock_id = l.id AND g.kind = ?2 AND g.value = ?3)`

// planLockSignalNewExistsSQL reports whether signal (?1 account, ?2 kind, ?3
// value) would create a new matched lock, without compiling unused subscription
// or fee subqueries from newMatchLocksSQL.
const planLockSignalNewExistsSQL = `
SELECT EXISTS(
  SELECT 1 FROM plan_lock_signals g JOIN plan_renewal_locks l ON l.id = g.lock_id
   WHERE g.kind = ?2 AND g.value = ?3 AND l.account_id <> ?1 AND ` + matchingLockSQL + `
     AND NOT EXISTS (SELECT 1 FROM plan_renewal_locks o
            WHERE o.account_id = ?1 AND o.plan = l.plan AND o.matched_ban_id = 0 AND o.matched_lock_id = l.id))`

// planLockSignalNewQ reports whether notePlanLockSignalTx has something to write.
func planLockSignalNewQ(ctx context.Context, q allowanceDB, accountID, kind, value string, _ time.Time) (bool, error) {
	own, err := hasRow(ctx, q, "plan lock signal", `SELECT EXISTS(`+ownLockSignalSQL+`)`, accountID, kind, value)
	if err != nil || own {
		return own, err
	}
	return hasRow(ctx, q, "plan lock match", planLockSignalNewExistsSQL, accountID, kind, value)
}

// notePlanLockSignalTx takes a card or sign-in that the account just used: the
// account's own non-renewals remember it, and those of other accounts that have
// it lock their plan here.
func notePlanLockSignalTx(ctx context.Context, conn *sql.Conn, accountID, kind, value string, now time.Time) error {
	if err := txExec(ctx, conn, "remember signal of a plan lock", `
INSERT OR IGNORE INTO plan_lock_signals (lock_id, kind, value, created_at_utc) SELECT s.*, ?4 FROM (`+ownLockSignalSQL+`) s`,
		accountID, kind, value, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return insertMatchLocksTx(ctx, conn, now, signalLockCandidatesSQL, accountID, kind, value)
}

const releaseMatchLocksSQL = `
UPDATE plan_renewal_locks INDEXED BY idx_plan_renewal_locks_active SET released_at_utc = ?, release_note = ?
 WHERE released_at_utc = '' AND (
   (matched_ban_id > 0 AND NOT EXISTS (SELECT 1 FROM subscription_ban_matches m JOIN subscription_bans b ON b.id = m.ban_id
     WHERE m.ban_id = plan_renewal_locks.matched_ban_id AND m.account_id = plan_renewal_locks.account_id AND m.released_at_utc = '' AND b.released_at_utc = ''))
   OR (matched_lock_id > 0 AND EXISTS (SELECT 1 FROM plan_renewal_locks o WHERE o.id = plan_renewal_locks.matched_lock_id AND o.released_at_utc <> ''))
   OR (matched_lock_id > 0 AND ` + nonstopLockSQL + `plan_renewal_locks.matched_lock_id)))`

// releaseMatchLocksTx releases the locks whose match, ban or original lock is
// released, and forgets the cards and sign-ins that no lock needs.
func releaseMatchLocksTx(ctx context.Context, conn *sql.Conn, at, note string) error {
	if err := txExec(ctx, conn, "release matched plan locks", releaseMatchLocksSQL, at, note); err != nil {
		return err
	}
	return dropPlanLockSignalsTx(ctx, conn)
}

const dropPlanLockSignalsSQL = `
DELETE FROM plan_lock_signals WHERE NOT ` + banMatchingOnSQL + ` OR EXISTS (SELECT 1 FROM plan_renewal_locks l WHERE l.id = plan_lock_signals.lock_id AND l.released_at_utc <> '')`

func dropPlanLockSignalsTx(ctx context.Context, conn *sql.Conn) error {
	return txExec(ctx, conn, "drop unused plan lock signals", dropPlanLockSignalsSQL)
}

// matchedRunningPlansQ returns the plans that run on a matched account, for the
// operator who decides about them.
func matchedRunningPlansQ(ctx context.Context, q allowanceDB, accountID string, now time.Time) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
SELECT 'pass' WHERE EXISTS (SELECT 1 FROM pass_subscriptions WHERE account_id = ?1 AND status IN (`+passLiveStatusSQL+`))
UNION ALL
SELECT 'unlimited' WHERE EXISTS (SELECT 1 FROM unlimited_subscriptions WHERE account_id = ?1 AND status IN (`+unlimitedLiveStatusSQL+`) AND status <> 'incomplete')
   OR EXISTS (SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND tier = 'unlimited' AND period_end_ms > ?2 AND `+unrevokedFeeSQL+`)`, accountID, now.UTC().UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("plan lock match: running plans: %w", err)
	}
	out, err := scanStrings(rows)
	if err == nil && out == nil {
		out = []string{}
	}
	return out, err
}
