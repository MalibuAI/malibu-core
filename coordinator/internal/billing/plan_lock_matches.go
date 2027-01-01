package billing

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Plan locks on matched accounts (SPEC-005 §2.1k item 14). While subscription
// ban matching is on, a plan that a ban stopped also stops, always at the end of
// the paid period, on every account matched with the ban
// (subscription_ban_matches). The other plan of such an account runs on, and an
// operator decides about it.
//
// The lock is an operator lock with matched_ban_id set, so everything that
// stops, refuses or emails about a locked plan covers it. It is written before
// Stripe is called, and the next pass of unfinished stops turns the renewal off.
// A cause never locks the same plan of an account twice, also not after an
// operator released it.

// lockCountsSQL leaves out the locks of matched accounts while matching is off.
// Its columns are those of the innermost plan_renewal_locks in the query.
const lockCountsSQL = `(matched_ban_id + matched_lock_id = 0 OR ` + banMatchingOnSQL + `)`

// planLockCauseSchema adds the cause to plan_renewal_locks (matched_lock_id is for
// a lock without a ban, which matches no other account yet). One account can then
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

func (s *Store) ensurePlanLockCause(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		has, err := hasRow(ctx, conn, "plan lock cause", `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plan_renewal_locks') WHERE name = 'matched_lock_id')`)
		if err != nil || has {
			return err
		}
		return txExec(ctx, conn, "plan lock cause", planLockCauseSchema)
	})
}

// Candidates for a lock: account_id, plan, ban_id, lock_id.
// subscription_bans comes first via idx_subscription_bans_active so the
// append-only subscription_ban_matches table is never scanned without stats.
const banLockCandidatesSQL = `
SELECT m.account_id, k.plan, m.ban_id, 0 AS lock_id
  FROM subscription_bans b INDEXED BY idx_subscription_bans_active
  CROSS JOIN plan_renewal_locks k INDEXED BY idx_plan_renewal_locks_operator
    ON k.account_id = b.account_id AND k.released_at_utc = '' AND k.source = 'operator' AND k.matched_ban_id = 0 AND k.matched_lock_id = 0
  CROSS JOIN subscription_ban_matches m
    ON m.ban_id = b.id AND m.released_at_utc = ''
 WHERE b.released_at_utc = ''
   AND NOT EXISTS (SELECT 1 FROM subscription_bans ob WHERE ob.account_id = m.account_id AND ob.released_at_utc = '')`

// newMatchLocksSQL are the candidates that their cause has not locked before. A
// ban locks only a plan that runs, since the match already refuses a new one.
// ?1 is the time of the lock and ?2 the same in ms.
const newMatchLocksSQL = `
SELECT account_id, plan, 'operator', 'period_end', COALESCE(sub, ''),
       'matched with subscription ban ' || ban_id, ?1, ban_id, lock_id
  FROM (SELECT DISTINCT c.*, CASE c.plan
          WHEN 'pass' THEN (SELECT stripe_subscription_id FROM pass_subscriptions x WHERE x.account_id = c.account_id AND x.status IN (` + passLiveStatusSQL + `) ORDER BY x.id DESC LIMIT 1)
          ELSE (SELECT stripe_subscription_id FROM unlimited_subscriptions x WHERE x.account_id = c.account_id AND x.status IN (` + unlimitedLiveStatusSQL + `) AND x.status <> 'incomplete' ORDER BY x.id DESC LIMIT 1)
        END AS sub FROM (` + banLockCandidatesSQL + `) c) n
 WHERE NOT EXISTS (SELECT 1 FROM plan_renewal_locks o
        WHERE o.account_id = n.account_id AND o.plan = n.plan AND o.matched_ban_id = n.ban_id AND o.matched_lock_id = n.lock_id)
   AND (sub IS NOT NULL OR (plan = 'unlimited' AND EXISTS (SELECT 1 FROM plan_fee_charges
        WHERE plan_fee_charges.account_id = n.account_id AND tier = 'unlimited' AND period_end_ms > ?2 AND ` + unrevokedFeeSQL + `)))`

const insertMatchLocksSQL = `
INSERT INTO plan_renewal_locks (account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc, matched_ban_id, matched_lock_id)` + newMatchLocksSQL

func insertMatchLocksTx(ctx context.Context, conn *sql.Conn, now time.Time) error {
	return txExec(ctx, conn, "lock matched plans", insertMatchLocksSQL,
		now.UTC().Format(time.RFC3339Nano), now.UTC().UnixMilli())
}

// refreshPlanLockMatchesTx locks the plans of every account that is matched by
// now.
func refreshPlanLockMatchesTx(ctx context.Context, conn *sql.Conn, now time.Time) error {
	if on, err := banMatchingOnQ(ctx, conn); err != nil || !on {
		return err
	}
	return insertMatchLocksTx(ctx, conn, now)
}

// releaseMatchLocksTx releases the locks whose match or ban is released.
const releaseMatchLocksSQL = `
UPDATE plan_renewal_locks INDEXED BY idx_plan_renewal_locks_active SET released_at_utc = ?, release_note = ?
 WHERE released_at_utc = '' AND matched_ban_id > 0 AND NOT EXISTS (SELECT 1 FROM subscription_ban_matches m JOIN subscription_bans b ON b.id = m.ban_id
     WHERE m.ban_id = plan_renewal_locks.matched_ban_id AND m.account_id = plan_renewal_locks.account_id AND m.released_at_utc = '' AND b.released_at_utc = '')`

func releaseMatchLocksTx(ctx context.Context, conn *sql.Conn, at, note string) error {
	return txExec(ctx, conn, "release matched plan locks", releaseMatchLocksSQL, at, note)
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
