package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// Per-(account, UTC day) running totals of the six sums allowanceBalance used
// to re-run on every allowance admit (SPEC-050-R007/R008): closed and active
// local allowance reservations, routed allowance charges and active routed
// allowance holds, media allowance charges and active media allowance holds.
// Before these totals existed every routed, media and local admit summed all
// of the account's allowance rows of the day inside its BEGIN IMMEDIATE
// transaction, so a busy account paid O(requests so far today) per request.
//
// Invariant: a totals row, when present, equals the same six sums over the
// rows in the hot tables right now. AFTER INSERT/UPDATE/DELETE triggers on
// each source table add the row's change to its (account_id, day) totals row
// in the same transaction as the write, whichever code path writes it
// (admit, close, reopen, late admit, reaper, retention delete). A trigger
// only UPDATEs a totals row that already exists; it never creates one.
//
// Rows are created lazily: the first allowance admit of an (account, day)
// that finds no row seeds it with one INSERT ... SELECT of the six sums.
// That statement runs inside the caller's BEGIN IMMEDIATE transaction, which
// holds the database write lock, so no write can land between the sums and
// the insert (and a write statement always reads the newest snapshot). Read
// paths outside a write transaction (the account view) never seed; they
// fall back to the sums when a row is absent.
//
// Lazy seeding is what keeps upgrades fast: installing or reinstalling the
// triggers deletes every totals row (they are a cache, rebuilt on demand)
// instead of summing the whole charge history at boot, so validate-boot and
// offline-copy deploys of a multi-GB database pay only CREATE TRIGGER. A row
// for a past day is pruned after allowanceDayTotalsKeepDays and re-seeded
// exactly if ever read again.
//
// Each trigger reads and writes only its own row and allowance_day_totals: a
// trigger naming another source table would make SQLite's table-rebuild
// RENAME fail. The triggers are versioned by name. Startup clears the totals
// and reinstalls the triggers whenever any trigger of the current version is
// missing (first run, a table rebuild that dropped one, or a database written
// by an older binary after its triggers were lost) or when an operator sets
// allowance_day_totals_meta.force_rebuild.
//
// An integer overflow fails the write (CHECK typeof = 'integer'), as the old
// SUM raised "integer overflow", instead of storing a REAL.
const allowanceDayTotalsSchema = `
CREATE TABLE IF NOT EXISTS allowance_day_totals (
    account_id TEXT NOT NULL,
    day TEXT NOT NULL,
    local_spent_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(local_spent_credits) = 'integer'),
    local_held_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(local_held_credits) = 'integer'),
    routed_spent_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(routed_spent_credits) = 'integer'),
    routed_held_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(routed_held_credits) = 'integer'),
    media_spent_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(media_spent_credits) = 'integer'),
    media_held_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(media_held_credits) = 'integer'),
    seeded_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, day)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_allowance_day_totals_day ON allowance_day_totals(day);
CREATE TABLE IF NOT EXISTS allowance_day_totals_meta (
    name TEXT PRIMARY KEY,
    value INTEGER NOT NULL
) WITHOUT ROWID;`

// allowanceDayTotalsVersion names the trigger set below. Change it whenever a
// trigger body changes so startup clears the totals and reinstalls them.
const allowanceDayTotalsVersion = 1

// allowanceDayTotalsTriggerPrefix is the name prefix of the current version's
// triggers; allowanceDayTotalsTriggerGlob matches every version's.
const (
	allowanceDayTotalsTriggerPrefix = "adt1_"
	allowanceDayTotalsTriggerGlob   = "adt[0-9]*_*"
)

// allowanceDayTotalsKeepDays is how many days before today a totals row is
// kept. Admits only read today and yesterday (admissionDay, late admits
// within routedLateAdmitClockPast), so older rows are never read on the hot
// path; one that is read again (the account view of an old day, which does
// not exist today) falls back to the sums.
const allowanceDayTotalsKeepDays = 3

// allowanceDayTotalsSourceTables must all exist before the triggers can be
// created; migrate creates them in ensureAllowanceTables.
var allowanceDayTotalsSourceTables = []string{
	"allowance_reservations", "routed_billing_charges", "routed_holds",
	"media_billing_charges", "media_holds",
}

// allowanceDayTotalsSeedSQL creates the (?1, ?2) totals row from the hot
// rows. It must run inside a write transaction (see the type comment). The
// six sums are the ones allowanceBalanceSums runs.
const allowanceDayTotalsSeedSQL = `
INSERT INTO allowance_day_totals (account_id, day,
    local_spent_credits, local_held_credits,
    routed_spent_credits, routed_held_credits,
    media_spent_credits, media_held_credits, seeded_at_utc)
SELECT ?1, ?2,
       COALESCE((SELECT SUM(CASE WHEN status = 'closed' THEN spent_credits ELSE 0 END) FROM allowance_reservations WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance'), 0),
       COALESCE((SELECT SUM(CASE WHEN status = 'active' THEN spent_credits + bound_credits ELSE 0 END) FROM allowance_reservations WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance'), 0),
       COALESCE((SELECT SUM(gross_credits) FROM routed_billing_charges WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance'), 0),
       COALESCE((SELECT SUM(bound_credits) FROM routed_holds WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance' AND status = 'active'), 0),
       COALESCE((SELECT SUM(gross_credits) FROM media_billing_charges WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance'), 0),
       COALESCE((SELECT SUM(bound_credits) FROM media_holds WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance' AND status = 'active'), 0),
       ?3
 WHERE true
ON CONFLICT(account_id, day) DO NOTHING`

// allowanceDayTotalsColumns are the counter columns in table order.
var allowanceDayTotalsColumns = []string{
	"local_spent_credits", "local_held_credits",
	"routed_spent_credits", "routed_held_credits",
	"media_spent_credits", "media_held_credits",
}

// adtAdd is one UPDATE that adds the column deltas to the (account, day)
// totals row when it exists. account, day and each delta are SQL expressions
// over NEW/OLD. Columns are written in table order so the DDL is stable.
func adtAdd(account, day string, deltas map[string]string) string {
	sets := make([]string, 0, len(deltas))
	for _, c := range allowanceDayTotalsColumns {
		if d, ok := deltas[c]; ok {
			sets = append(sets, c+" = "+c+" + ("+d+")")
		}
	}
	return `UPDATE allowance_day_totals SET ` + strings.Join(sets, ", ") +
		` WHERE account_id = ` + account + ` AND day = ` + day + `;`
}

// allowanceDayTotalsTriggers are the triggers that keep allowance_day_totals
// equal to its source sums. Rows that change nothing are skipped, so a
// prepaid charge or hold costs only the WHEN evaluation.
func allowanceDayTotalsTriggers() []plTrigger {
	const v = allowanceDayTotalsTriggerPrefix
	type source struct {
		short, table string
		cols         map[string]func(r string) string
	}
	charge := func(r string) string {
		return "CASE WHEN " + r + ".funding = 'allowance' THEN " + r + ".gross_credits ELSE 0 END"
	}
	hold := func(r string) string {
		return "CASE WHEN " + r + ".funding = 'allowance' AND " + r + ".status = 'active' THEN " + r + ".bound_credits ELSE 0 END"
	}
	sources := []source{
		{"ar", "allowance_reservations", map[string]func(string) string{
			"local_spent_credits": func(r string) string {
				return "CASE WHEN " + r + ".funding = 'allowance' AND " + r + ".status = 'closed' THEN " + r + ".spent_credits ELSE 0 END"
			},
			"local_held_credits": func(r string) string {
				return "CASE WHEN " + r + ".funding = 'allowance' AND " + r + ".status = 'active' THEN " + r + ".spent_credits + " + r + ".bound_credits ELSE 0 END"
			},
		}},
		{"rbc", "routed_billing_charges", map[string]func(string) string{"routed_spent_credits": charge}},
		{"rh", "routed_holds", map[string]func(string) string{"routed_held_credits": hold}},
		{"mbc", "media_billing_charges", map[string]func(string) string{"media_spent_credits": charge}},
		{"mh", "media_holds", map[string]func(string) string{"media_held_credits": hold}},
	}
	var out []plTrigger
	for _, src := range sources {
		// Columns in table order, for stable DDL.
		var cols []string
		for _, c := range allowanceDayTotalsColumns {
			if _, ok := src.cols[c]; ok {
				cols = append(cols, c)
			}
		}
		deltas := func(r string, sign func(string) string) map[string]string {
			m := make(map[string]string, len(cols))
			for _, c := range cols {
				m[c] = sign(src.cols[c](r))
			}
			return m
		}
		nonZero := func(r string) string {
			parts := make([]string, 0, len(cols))
			for _, c := range cols {
				parts = append(parts, "("+src.cols[c](r)+") <> 0")
			}
			return strings.Join(parts, " OR ")
		}
		changed := []string{"OLD.account_id IS NOT NEW.account_id", "OLD.day IS NOT NEW.day"}
		for _, c := range cols {
			changed = append(changed, "("+src.cols[c]("OLD")+") IS NOT ("+src.cols[c]("NEW")+")")
		}
		id := func(s string) string { return s }
		out = append(out,
			plTrigger{v + src.short + "_ins", src.table, "INSERT", nonZero("NEW"),
				adtAdd("NEW.account_id", "NEW.day", deltas("NEW", id))},
			plTrigger{v + src.short + "_upd", src.table, "UPDATE", strings.Join(changed, " OR "),
				adtAdd("OLD.account_id", "OLD.day", deltas("OLD", neg)) + "\n" +
					adtAdd("NEW.account_id", "NEW.day", deltas("NEW", id))},
			plTrigger{v + src.short + "_del", src.table, "DELETE", nonZero("OLD"),
				adtAdd("OLD.account_id", "OLD.day", deltas("OLD", neg))},
		)
	}
	return out
}

// ensureAllowanceDayTotals creates the totals table and, when any trigger of
// the current version is missing, the version differs, or a rebuild was
// requested, drops every adt trigger, clears the totals and installs the
// current triggers, in one write transaction. Clearing is O(totals rows),
// never O(charge history): rows re-seed lazily on the next admit.
func (s *Store) ensureAllowanceDayTotals(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, allowanceDayTotalsSchema); err != nil {
		return fmt.Errorf("allowance day totals: schema: %w", err)
	}
	triggers := allowanceDayTotalsTriggers()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, t := range allowanceDayTotalsSourceTables {
			ok, err := tableExistsTx(ctx, conn, t)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("allowance day totals: source table %s missing", t)
			}
		}
		n, err := matchingAllowanceDayTotalsTriggers(ctx, conn, triggers)
		if err != nil {
			return err
		}
		var version, force int64
		if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT value FROM allowance_day_totals_meta WHERE name = 'version'), 0),
       COALESCE((SELECT value FROM allowance_day_totals_meta WHERE name = 'force_rebuild'), 0)`).Scan(&version, &force); err != nil {
			return fmt.Errorf("allowance day totals: meta: %w", err)
		}
		if n == len(triggers) && version == allowanceDayTotalsVersion && force == 0 {
			return nil
		}
		started := time.Now()
		cleared, err := reinstallAllowanceDayTotalsTx(ctx, conn, triggers)
		if err != nil {
			return err
		}
		log.Printf("allowance day totals: installed v%d triggers (had %d/%d, version %d, force %d); cleared %d cached rows in %s",
			allowanceDayTotalsVersion, n, len(triggers), version, force, cleared, time.Since(started).Round(time.Millisecond))
		return nil
	})
}

// matchingAllowanceDayTotalsTriggers counts the current triggers whose stored
// definition is byte-identical to the one this binary would create, on the
// table it names. A trigger body edited without a version bump, or by hand,
// does not count, so startup reinstalls the set and clears the cache.
func matchingAllowanceDayTotalsTriggers(ctx context.Context, q allowanceDB, triggers []plTrigger) (int, error) {
	n := 0
	for _, t := range triggers {
		var stored, table string
		err := q.QueryRowContext(ctx, `SELECT sql, tbl_name FROM sqlite_master WHERE type = 'trigger' AND name = ?`, t.name).Scan(&stored, &table)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("allowance day totals: read trigger %s: %w", t.name, err)
		}
		if table == t.table && stored == t.ddl() {
			n++
		}
	}
	return n, nil
}

// reinstallAllowanceDayTotalsIfPresentTx reinstalls the triggers and clears
// the cache inside a caller's write transaction that rebuilt a source table
// (the rebuild's DROP TABLE dropped that table's triggers), so no write can
// land between the rebuild and the reinstall with stale cached rows. It does
// nothing before the totals table first exists.
func reinstallAllowanceDayTotalsIfPresentTx(ctx context.Context, conn *sql.Conn) error {
	for _, t := range append([]string{"allowance_day_totals", "allowance_day_totals_meta"}, allowanceDayTotalsSourceTables...) {
		ok, err := tableExistsTx(ctx, conn, t)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
	_, err := reinstallAllowanceDayTotalsTx(ctx, conn, allowanceDayTotalsTriggers())
	return err
}

func reinstallAllowanceDayTotalsTx(ctx context.Context, conn *sql.Conn, triggers []plTrigger) (int64, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name GLOB ?`, allowanceDayTotalsTriggerGlob)
	if err != nil {
		return 0, fmt.Errorf("allowance day totals: list old triggers: %w", err)
	}
	var old []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return 0, err
		}
		old = append(old, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	for _, name := range old {
		if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+strings.ReplaceAll(name, `"`, `""`)+`"`); err != nil {
			return 0, fmt.Errorf("allowance day totals: drop trigger %s: %w", name, err)
		}
	}
	// With the triggers gone, every row may be stale: drop them all and let
	// the next admit of each (account, day) re-seed from the hot rows.
	res, err := conn.ExecContext(ctx, `DELETE FROM allowance_day_totals`)
	if err != nil {
		return 0, fmt.Errorf("allowance day totals: clear: %w", err)
	}
	cleared, _ := res.RowsAffected()
	for _, t := range triggers {
		if _, err := conn.ExecContext(ctx, t.ddl()); err != nil {
			return 0, fmt.Errorf("allowance day totals: create trigger %s: %w", t.name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO allowance_day_totals_meta (name, value) VALUES ('version', ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, allowanceDayTotalsVersion); err != nil {
		return 0, fmt.Errorf("allowance day totals: version: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM allowance_day_totals_meta WHERE name = 'force_rebuild'`); err != nil {
		return 0, fmt.Errorf("allowance day totals: clear force_rebuild: %w", err)
	}
	return cleared, nil
}

// AllowanceDayTotalsStats counts how allowance balances were answered since
// process start: from a totals row (Hits), by seeding a row inside a write
// transaction (Seeds), by the six sums for a day with a grant and no row on
// a read path (Fallbacks; the admit path seeds instead, so this stays near
// zero there), or for a day without a grant, where the sums are empty index
// ranges (NoGrant; ordinary prepaid traffic). Pruned counts rows removed by
// PruneAllowanceDayTotals.
type AllowanceDayTotalsStats struct {
	Hits, Seeds, Fallbacks, NoGrant, Pruned uint64
}

var allowanceDayTotalsCounters struct {
	hits, seeds, fallbacks, noGrant, pruned atomic.Uint64
}

// AllowanceDayTotalsCounters returns the process-wide counters.
func AllowanceDayTotalsCounters() AllowanceDayTotalsStats {
	return AllowanceDayTotalsStats{
		Hits:      allowanceDayTotalsCounters.hits.Load(),
		Seeds:     allowanceDayTotalsCounters.seeds.Load(),
		Fallbacks: allowanceDayTotalsCounters.fallbacks.Load(),
		NoGrant:   allowanceDayTotalsCounters.noGrant.Load(),
		Pruned:    allowanceDayTotalsCounters.pruned.Load(),
	}
}

// allowanceDayTotalsRow reads the (account, day) totals row as spent and held.
func allowanceDayTotalsRow(ctx context.Context, q allowanceDB, accountID, day string) (spent, held int64, found bool, err error) {
	var ls, lh, rs, rh, ms, mh int64
	err = q.QueryRowContext(ctx, `
SELECT local_spent_credits, local_held_credits, routed_spent_credits, routed_held_credits, media_spent_credits, media_held_credits
  FROM allowance_day_totals WHERE account_id = ? AND day = ?`, accountID, day).Scan(&ls, &lh, &rs, &rh, &ms, &mh)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("allowance: day totals: %w", err)
	}
	return ls + rs + ms, lh + rh + mh, true, nil
}

// seedAllowanceDayTotalsTx creates the (account, day) row from the hot rows
// when absent. Callers run it inside BEGIN IMMEDIATE, but its correctness
// does not depend on that: it is one INSERT ... SELECT, and SQLite takes the
// write lock before a write statement reads anything, so the sums and the
// insert see the same, newest state. In autocommit mode the statement is its
// own write transaction; inside a deferred transaction whose read snapshot
// went stale, SQLite refuses the write (SQLITE_BUSY_SNAPSHOT) rather than
// insert stale sums. It takes a *sql.Conn so a pooled *sql.DB cannot split
// the seed from the read that follows it.
func seedAllowanceDayTotalsTx(ctx context.Context, q *sql.Conn, accountID, day string, now time.Time) error {
	if _, err := q.ExecContext(ctx, allowanceDayTotalsSeedSQL, accountID, day, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("allowance: seed day totals: %w", err)
	}
	return nil
}

// PruneAllowanceDayTotals deletes totals rows for days more than
// allowanceDayTotalsKeepDays before now's day, at most limit rows per call.
// The rows are a cache of the sums, so pruning never changes a balance.
func (s *Store) PruneAllowanceDayTotals(ctx context.Context, now time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 5000
	}
	cutoff := allowanceDay(now.Add(-time.Duration(allowanceDayTotalsKeepDays) * 24 * time.Hour))
	res, err := s.db.ExecContext(ctx, `
DELETE FROM allowance_day_totals WHERE (account_id, day) IN (
    SELECT account_id, day FROM allowance_day_totals WHERE day < ? LIMIT ?)`, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("allowance: prune day totals: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		allowanceDayTotalsCounters.pruned.Add(uint64(n))
	}
	return n, nil
}

// AllowanceDayTotalsMismatch is one totals row that differs from the sums.
type AllowanceDayTotalsMismatch struct {
	AccountID string
	Day       string
	Column    string
	Stored    int64
	Expected  int64
}

// VerifyAllowanceDayTotals compares every totals row for days on or after
// sinceDay ("" for all) with the six sums over the hot rows, in one read
// transaction, and returns the rows that differ. It is O(rows of those
// days): an operator check and the parity tests' oracle, never a hot path.
func (s *Store) VerifyAllowanceDayTotals(ctx context.Context, sinceDay string) ([]AllowanceDayTotalsMismatch, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := sqliteutil.BeginDeferred(ctx, conn); err != nil {
		return nil, err
	}
	defer sqliteutil.Rollback(conn)
	rows, err := conn.QueryContext(ctx, `
SELECT account_id, day, `+strings.Join(allowanceDayTotalsColumns, ", ")+`
  FROM allowance_day_totals WHERE day >= ? ORDER BY account_id, day`, sinceDay)
	if err != nil {
		return nil, fmt.Errorf("allowance day totals: verify list: %w", err)
	}
	type stored struct {
		account, day string
		vals         [6]int64
	}
	var all []stored
	for rows.Next() {
		var r stored
		if err := rows.Scan(&r.account, &r.day, &r.vals[0], &r.vals[1], &r.vals[2], &r.vals[3], &r.vals[4], &r.vals[5]); err != nil {
			_ = rows.Close()
			return nil, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	var out []AllowanceDayTotalsMismatch
	for _, r := range all {
		want, err := allowanceBalanceSums(ctx, conn, r.account, r.day)
		if err != nil {
			return nil, err
		}
		for i, c := range allowanceDayTotalsColumns {
			if r.vals[i] != want[i] {
				out = append(out, AllowanceDayTotalsMismatch{AccountID: r.account, Day: r.day, Column: c, Stored: r.vals[i], Expected: want[i]})
			}
		}
	}
	return out, nil
}
