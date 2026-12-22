package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"
)

// Incremental hourly and daily rollups of routed_billing_charges (net of
// promo_credit_charges) backing /admin/explorer/sales and
// /admin/explorer/plans-usage so both stay well under explorer.query_timeout_ms
// at 10M+ routed charge rows.
//
// Design follows prepaid_ledger_totals and earnings_rollup:
//   - Startup (ensureRoutedChargeRollups) is strictly O(1): it checks source
//     tables, creates the empty rollup/pending/meta tables, and—when any rcr1_*
//     trigger is missing, version differs, or force_rebuild = 1—records
//     backfill watermarks, clears old rollup rows, and installs the triggers in
//     one short transaction wrapped in retrySQLiteBusy.
//   - Existing-table indexes (idx_routed_charges_account_charged_at and
//     idx_media_charges_charged_at) are NOT auto-built during daemon startup;
//     operators build them out-of-band via `coordinator migrate-indexes`
//     (EnsureRoutedChargeRollupIndexes), matching SPEC-002 v1.4.2 R-2 / ISS-188.
//   - Background maintenance (RunRoutedChargeRollupMaintenance) performs the
//     initial/reset backfill in bounded charge_id and promo_id keyset batches
//     using maintenanceTransact, drains routed_charge_promo_pending in bounded
//     single-join batches, prunes aged hourly rows past retention, and runs a
//     periodic read-only drift check. While backfill_complete = 0 or
//     force_rebuild = 1, explorer endpoints return 503 rollup_not_ready rather
//     than serving incomplete or stale aggregates.
//   - AFTER triggers on routed_billing_charges maintain request, token, and
//     prepaid-gross columns in both rollups touching only NEW/OLD and rollup
//     tables (never another source table, preserving SQLite table-rebuild
//     RENAME safety).
//   - CloseRoutedHold calls applyRoutedChargePromoRollupTx in the same write
//     transaction using the promoID returned by settlePromoHoldWithIDTx and
//     removes the pending marker with a single conditional DELETE, keeping
//     routed_charge_promo_pending empty in steady state.
//   - All numeric columns CHECK(typeof(col) = 'integer') so overflow fails
//     loudly instead of silently promoting to REAL.
const routedChargeRollupSchema = `
CREATE TABLE IF NOT EXISTS routed_charge_hourly_rollup (
    hour_utc TEXT NOT NULL,
    account_id TEXT NOT NULL,
    model TEXT NOT NULL,
    funding TEXT NOT NULL,
    unlimited_applied INTEGER NOT NULL,
    requests INTEGER NOT NULL DEFAULT 0 CHECK(typeof(requests) = 'integer'),
    prepaid_gross_positive_requests INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_gross_positive_requests) = 'integer'),
    prepaid_fully_promo_requests INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_fully_promo_requests) = 'integer'),
    prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prompt_tokens) = 'integer'),
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(typeof(cached_prompt_tokens) = 'integer'),
    completion_tokens INTEGER NOT NULL DEFAULT 0 CHECK(typeof(completion_tokens) = 'integer'),
    prepaid_gross_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_gross_credits) = 'integer'),
    prepaid_promo_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_promo_credits) = 'integer'),
    PRIMARY KEY (hour_utc, account_id, model, funding, unlimited_applied)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_rchr_account_hour ON routed_charge_hourly_rollup(account_id, hour_utc);

CREATE TABLE IF NOT EXISTS routed_charge_daily_rollup (
    day_utc TEXT NOT NULL,
    account_id TEXT NOT NULL,
    model TEXT NOT NULL,
    funding TEXT NOT NULL,
    unlimited_applied INTEGER NOT NULL,
    requests INTEGER NOT NULL DEFAULT 0 CHECK(typeof(requests) = 'integer'),
    prepaid_gross_positive_requests INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_gross_positive_requests) = 'integer'),
    prepaid_fully_promo_requests INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_fully_promo_requests) = 'integer'),
    prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prompt_tokens) = 'integer'),
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(typeof(cached_prompt_tokens) = 'integer'),
    completion_tokens INTEGER NOT NULL DEFAULT 0 CHECK(typeof(completion_tokens) = 'integer'),
    prepaid_gross_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_gross_credits) = 'integer'),
    prepaid_promo_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(prepaid_promo_credits) = 'integer'),
    PRIMARY KEY (day_utc, account_id, model, funding, unlimited_applied)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_rcdr_account_day ON routed_charge_daily_rollup(account_id, day_utc);

CREATE TABLE IF NOT EXISTS routed_charge_promo_pending (
    promo_id INTEGER PRIMARY KEY,
    delta_promo INTEGER NOT NULL DEFAULT 0 CHECK(typeof(delta_promo) = 'integer'),
    delta_full INTEGER NOT NULL DEFAULT 0 CHECK(typeof(delta_full) = 'integer')
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS routed_charge_rollup_meta (
    name TEXT PRIMARY KEY,
    value INTEGER NOT NULL
) WITHOUT ROWID;`

const (
	// routedChargeRollupVersion names the trigger set below. Bump whenever a
	// trigger body changes so startup triggers an O(1) reset + chunked backfill.
	routedChargeRollupVersion       = 1
	routedChargeHourlyRetentionDays = 150
	defaultRCRBackfillChargeBatch   = 10_000
	defaultRCRBackfillPromoBatch    = 5_000
	defaultRCRPendingDrainBatch     = 1_000
	defaultRCRPruneBatch            = 1_000
	defaultRCRIdleInterval          = 10 * time.Second
	routedChargeRollupCheckTimeout  = 15 * time.Minute
)

var (
	// Overridable in tests.
	rcrBackfillChargeBatch = defaultRCRBackfillChargeBatch
	rcrBackfillPromoBatch  = defaultRCRBackfillPromoBatch
	rcrPendingDrainBatch   = defaultRCRPendingDrainBatch
	rcrPruneBatch          = defaultRCRPruneBatch
	rcrIdleInterval        = defaultRCRIdleInterval
)

var routedChargeRollupIndexes = []struct {
	table string
	ddl   string
}{
	{"routed_billing_charges", `CREATE INDEX IF NOT EXISTS idx_routed_charges_account_charged_at ON routed_billing_charges(account_id, charged_at)`},
	{"media_billing_charges", `CREATE INDEX IF NOT EXISTS idx_media_charges_charged_at ON media_billing_charges(charged_at)`},
}

var routedChargeRollupSourceTables = []string{
	"routed_billing_charges",
	"media_billing_charges",
	"promo_credit_charges",
}

// EnsureRoutedChargeRollupIndexes creates the additive read indexes used by
// explorer /plans-usage and /sales. Intended for the operator-run
// `coordinator migrate-indexes` subcommand (never called on daemon startup).
func EnsureRoutedChargeRollupIndexes(ctx context.Context, db *sql.DB) error {
	for _, item := range routedChargeRollupIndexes {
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, item.table).Scan(&exists); err != nil {
			return fmt.Errorf("routed charge rollups: check table %s: %w", item.table, err)
		}
		if exists == 0 {
			continue
		}
		if _, err := db.ExecContext(ctx, item.ddl); err != nil {
			return fmt.Errorf("routed charge rollups: create index on %s: %w", item.table, err)
		}
	}
	return nil
}

func rcrModelExpr(r string) string {
	return "COALESCE(NULLIF(" + r + ".normalized_model, ''), " + r + ".model)"
}

func rcrPrepaidPosExpr(r string) string {
	return "CASE WHEN " + r + ".funding = 'prepaid' AND " + r + ".gross_credits > 0 THEN 1 ELSE 0 END"
}

func rcrPrepaidGrossExpr(r string) string {
	return "CASE WHEN " + r + ".funding = 'prepaid' THEN " + r + ".gross_credits ELSE 0 END"
}

func rcrPromoExpr(r string) string {
	return "CASE WHEN " + r + ".source_type = 'routed' THEN " + r + ".promo_credits ELSE 0 END"
}

func rcrFullPromoExpr(r string) string {
	return "CASE WHEN " + r + ".source_type = 'routed' AND " + r + ".gross_credits > 0 AND " + r + ".promo_credits >= " + r + ".gross_credits THEN 1 ELSE 0 END"
}

func rcrUpsertCharge(table, bucketCol, bucketExpr, r string, sign int) string {
	s := func(expr string) string {
		if sign < 0 {
			return "-(" + expr + ")"
		}
		return expr
	}
	reqVal := "1"
	if sign < 0 {
		reqVal = "-1"
	}
	return `INSERT INTO ` + table + ` (` + bucketCol + `, account_id, model, funding, unlimited_applied,
    requests, prepaid_gross_positive_requests, prompt_tokens, cached_prompt_tokens, completion_tokens, prepaid_gross_credits)
VALUES (` + bucketExpr + `, ` + r + `.account_id, ` + rcrModelExpr(r) + `, ` + r + `.funding, ` + r + `.unlimited_applied,
    ` + reqVal + `, ` + s(rcrPrepaidPosExpr(r)) + `, ` + s(r+".prompt_tokens") + `, ` + s(r+".cached_prompt_tokens") + `, ` + s(r+".completion_tokens") + `, ` + s(rcrPrepaidGrossExpr(r)) + `)
ON CONFLICT(` + bucketCol + `, account_id, model, funding, unlimited_applied) DO UPDATE SET
    requests = requests + excluded.requests,
    prepaid_gross_positive_requests = prepaid_gross_positive_requests + excluded.prepaid_gross_positive_requests,
    prompt_tokens = prompt_tokens + excluded.prompt_tokens,
    cached_prompt_tokens = cached_prompt_tokens + excluded.cached_prompt_tokens,
    completion_tokens = completion_tokens + excluded.completion_tokens,
    prepaid_gross_credits = prepaid_gross_credits + excluded.prepaid_gross_credits;`
}

func routedChargeRollupTriggers() []plTrigger {
	const v = "rcr1_"
	setForceRebuild := `INSERT INTO routed_charge_rollup_meta (name, value) VALUES ('force_rebuild', 1)
ON CONFLICT(name) DO UPDATE SET value = 1;`
	rbcAdd := func(r string, sign int) string {
		return rcrUpsertCharge("routed_charge_hourly_rollup", "hour_utc", "substr("+r+".charged_at, 1, 13)", r, sign) + "\n" +
			rcrUpsertCharge("routed_charge_daily_rollup", "day_utc", "substr("+r+".charged_at, 1, 10)", r, sign)
	}
	pccUpsert := func(idExpr, dPromo, dFull string) string {
		return `INSERT INTO routed_charge_promo_pending (promo_id, delta_promo, delta_full)
VALUES (` + idExpr + `, ` + dPromo + `, ` + dFull + `)
ON CONFLICT(promo_id) DO UPDATE SET
    delta_promo = delta_promo + excluded.delta_promo,
    delta_full = delta_full + excluded.delta_full;`
	}
	pccUpsertAndClean := func(idExpr, dPromo, dFull string) string {
		return pccUpsert(idExpr, dPromo, dFull) + "\n" +
			`DELETE FROM routed_charge_promo_pending WHERE promo_id = ` + idExpr + ` AND delta_promo = 0 AND delta_full = 0;`
	}
	keyUnchanged := "OLD.account_id IS NEW.account_id AND OLD.request_id IS NEW.request_id" +
		" AND OLD.charged_at IS NEW.charged_at AND " + rcrModelExpr("OLD") + " IS " + rcrModelExpr("NEW") +
		" AND OLD.funding IS NEW.funding AND OLD.unlimited_applied IS NEW.unlimited_applied" +
		" AND OLD.gross_credits IS NEW.gross_credits"
	promoDiff := "(" + rcrPromoExpr("NEW") + " - " + rcrPromoExpr("OLD") + ")"
	fullDiff := "(" + rcrFullPromoExpr("NEW") + " - " + rcrFullPromoExpr("OLD") + ")"

	return []plTrigger{
		{v + "rbc_ins", "routed_billing_charges", "INSERT", "", rbcAdd("NEW", 1)},
		// Non-key token-count updates adjust rollups in place; key/gross updates
		// go exclusively to rcr1_rbc_upd_key to avoid redundant upserts.
		{v + "rbc_upd", "routed_billing_charges", "UPDATE",
			keyUnchanged + " AND (OLD.prompt_tokens IS NOT NEW.prompt_tokens OR OLD.cached_prompt_tokens IS NOT NEW.cached_prompt_tokens OR OLD.completion_tokens IS NOT NEW.completion_tokens)",
			rbcAdd("OLD", -1) + "\n" + rbcAdd("NEW", 1)},
		{v + "rbc_upd_key", "routed_billing_charges", "UPDATE",
			"NOT (" + keyUnchanged + ")",
			setForceRebuild},
		{v + "rbc_del", "routed_billing_charges", "DELETE", "",
			rbcAdd("OLD", -1) + "\n" +
				`INSERT INTO routed_charge_rollup_meta (name, value)
SELECT 'force_rebuild', 1 WHERE OLD.funding = 'prepaid' AND OLD.gross_credits > 0
ON CONFLICT(name) DO UPDATE SET value = 1;`},

		// On fresh insert, delta_promo is guaranteed nonzero by WHEN, so skip
		// any dead zero-cleanup DELETE on the hot path.
		{v + "pcc_ins", "promo_credit_charges", "INSERT",
			"NEW.source_type = 'routed' AND NEW.promo_credits <> 0",
			pccUpsert("NEW.id", "NEW.promo_credits", rcrFullPromoExpr("NEW"))},
		{v + "pcc_upd", "promo_credit_charges", "UPDATE",
			"(OLD.source_type = 'routed' OR NEW.source_type = 'routed') AND OLD.id IS NEW.id AND OLD.account_id IS NEW.account_id AND OLD.request_id IS NEW.request_id AND (" + promoDiff + " <> 0 OR " + fullDiff + " <> 0)",
			pccUpsertAndClean("NEW.id", promoDiff, fullDiff)},
		{v + "pcc_upd_key", "promo_credit_charges", "UPDATE",
			"(OLD.source_type = 'routed' OR NEW.source_type = 'routed') AND (OLD.id IS NOT NEW.id OR OLD.account_id IS NOT NEW.account_id OR OLD.request_id IS NOT NEW.request_id)",
			setForceRebuild},
		{v + "pcc_del", "promo_credit_charges", "DELETE",
			"OLD.source_type = 'routed' OR EXISTS (SELECT 1 FROM routed_charge_promo_pending WHERE promo_id = OLD.id)",
			setForceRebuild},
	}
}

func (s *Store) ensureRoutedChargeRollups(ctx context.Context) error {
	return retrySQLiteBusy(ctx, "routed charge rollup migration", providerEarningsRollupMigrationBudget, time.Sleep, func() error {
		return s.ensureRoutedChargeRollupsOnce(ctx)
	})
}

func (s *Store) ensureRoutedChargeRollupsOnce(ctx context.Context) error {
	triggers := routedChargeRollupTriggers()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, t := range routedChargeRollupSourceTables {
			ok, err := tableExistsTx(ctx, conn, t)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("routed charge rollups: source table %s missing", t)
			}
		}
		if _, err := conn.ExecContext(ctx, routedChargeRollupSchema); err != nil {
			return fmt.Errorf("routed charge rollups: schema: %w", err)
		}
		present, err := routedChargeRollupTriggersPresent(ctx, conn, triggers)
		if err != nil {
			return err
		}
		if present {
			return nil
		}
		highCharge, highPromo, complete, err := resetRoutedChargeRollupsTx(ctx, conn, triggers)
		if err != nil {
			return err
		}
		if complete {
			log.Printf("routed charge rollups: installed v%d (empty source tables; backfill complete)", routedChargeRollupVersion)
		} else {
			log.Printf("routed charge rollups: reset v%d; background backfill pending (charge_id<=%d promo_id<=%d)", routedChargeRollupVersion, highCharge, highPromo)
		}
		return nil
	})
}

func routedChargeRollupTriggersPresent(ctx context.Context, conn *sql.Conn, triggers []plTrigger) (bool, error) {
	n, err := installedPrepaidLedgerTriggers(ctx, conn, triggers)
	if err != nil {
		return false, err
	}
	var version, force int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'version'), 0),
       COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'force_rebuild'), 0)`).Scan(&version, &force); err != nil {
		return false, fmt.Errorf("routed charge rollups: meta: %w", err)
	}
	if force != 0 {
		log.Printf("routed charge rollups: rebuild requested (force_rebuild)")
	}
	return n == len(triggers) && version == routedChargeRollupVersion && force == 0, nil
}

func setRCRMetaTx(ctx context.Context, conn *sql.Conn, name string, value int64) error {
	_, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_rollup_meta (name, value) VALUES (?, ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value)
	return err
}

func getRCRMetaTx(ctx context.Context, q sqlQueryer, name string) (int64, error) {
	var v int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = ?), 0)`, name).Scan(&v)
	return v, err
}

// resetRoutedChargeRollupsTx installs rcr1_* triggers and records backfill
// watermarks in O(1) time without scanning routed_billing_charges or
// promo_credit_charges. Rows inserted after commit have AUTOINCREMENT ids
// strictly above the recorded watermarks and are tracked live by triggers.
func resetRoutedChargeRollupsTx(ctx context.Context, conn *sql.Conn, triggers []plTrigger) (highCharge, highPromo int64, complete bool, err error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name GLOB 'rcr[0-9]*_*'`)
	if err != nil {
		return 0, 0, false, fmt.Errorf("routed charge rollups: list old triggers: %w", err)
	}
	var old []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return 0, 0, false, err
		}
		old = append(old, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, 0, false, err
	}
	_ = rows.Close()
	for _, name := range old {
		if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+strings.ReplaceAll(name, `"`, `""`)+`"`); err != nil {
			return 0, 0, false, fmt.Errorf("routed charge rollups: drop trigger %s: %w", name, err)
		}
	}
	for _, tbl := range []string{"routed_charge_hourly_rollup", "routed_charge_daily_rollup", "routed_charge_promo_pending"} {
		if _, err := conn.ExecContext(ctx, `DELETE FROM `+tbl); err != nil {
			return 0, 0, false, fmt.Errorf("routed charge rollups: clear %s: %w", tbl, err)
		}
	}
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(charge_id), 0) FROM routed_billing_charges`).Scan(&highCharge); err != nil {
		return 0, 0, false, fmt.Errorf("routed charge rollups: charge watermark: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM promo_credit_charges`).Scan(&highPromo); err != nil {
		return 0, 0, false, fmt.Errorf("routed charge rollups: promo watermark: %w", err)
	}
	epoch, err := getRCRMetaTx(ctx, conn, "backfill_epoch")
	if err != nil {
		return 0, 0, false, err
	}
	epoch++
	complete = highCharge == 0 && highPromo == 0
	var completeInt int64
	if complete {
		completeInt = 1
	}
	for _, t := range triggers {
		if _, err := conn.ExecContext(ctx, t.ddl()); err != nil {
			return 0, 0, false, fmt.Errorf("routed charge rollups: create trigger %s: %w", t.name, err)
		}
	}
	for _, kv := range []struct {
		name string
		val  int64
	}{
		{"version", routedChargeRollupVersion},
		{"backfill_epoch", epoch},
		{"backfill_high_id", highCharge},
		{"backfill_cursor_id", 0},
		{"backfill_promo_high_id", highPromo},
		{"backfill_promo_cursor_id", 0},
		{"backfill_complete", completeInt},
	} {
		if err := setRCRMetaTx(ctx, conn, kv.name, kv.val); err != nil {
			return 0, 0, false, fmt.Errorf("routed charge rollups: meta %s: %w", kv.name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM routed_charge_rollup_meta WHERE name = 'force_rebuild'`); err != nil {
		return 0, 0, false, fmt.Errorf("routed charge rollups: clear force_rebuild: %w", err)
	}
	return highCharge, highPromo, complete, nil
}

type rcrBucketKey struct {
	bucket, account, model, funding string
	unlimited                       int
}

type rcrBucketDelta struct {
	requests, grossPos, fullPromo int64
	prompt, cached, completion    int64
	gross, promo                  int64
}

func checkedAddSigned(a, b int64) (int64, bool) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, false
	}
	return a + b, true
}

func addRCRDelta(m map[rcrBucketKey]rcrBucketDelta, k rcrBucketKey, d rcrBucketDelta) error {
	cur := m[k]
	var ok bool
	if cur.requests, ok = checkedAddSigned(cur.requests, d.requests); !ok {
		return fmt.Errorf("routed charge rollups: requests overflow")
	}
	if cur.grossPos, ok = checkedAddSigned(cur.grossPos, d.grossPos); !ok {
		return fmt.Errorf("routed charge rollups: gross_pos overflow")
	}
	if cur.fullPromo, ok = checkedAddSigned(cur.fullPromo, d.fullPromo); !ok {
		return fmt.Errorf("routed charge rollups: full_promo overflow")
	}
	if cur.prompt, ok = checkedAddSigned(cur.prompt, d.prompt); !ok {
		return fmt.Errorf("routed charge rollups: prompt_tokens overflow")
	}
	if cur.cached, ok = checkedAddSigned(cur.cached, d.cached); !ok {
		return fmt.Errorf("routed charge rollups: cached_prompt_tokens overflow")
	}
	if cur.completion, ok = checkedAddSigned(cur.completion, d.completion); !ok {
		return fmt.Errorf("routed charge rollups: completion_tokens overflow")
	}
	if cur.gross, ok = checkedAddSigned(cur.gross, d.gross); !ok {
		return fmt.Errorf("routed charge rollups: gross_credits overflow")
	}
	if cur.promo, ok = checkedAddSigned(cur.promo, d.promo); !ok {
		return fmt.Errorf("routed charge rollups: promo_credits overflow")
	}
	m[k] = cur
	return nil
}

func applyRCRDeltaMapTx(ctx context.Context, conn *sql.Conn, table, bucketCol string, m map[rcrBucketKey]rcrBucketDelta) error {
	if len(m) == 0 {
		return nil
	}
	stmt, err := conn.PrepareContext(ctx, `
INSERT INTO `+table+` (`+bucketCol+`, account_id, model, funding, unlimited_applied,
    requests, prepaid_gross_positive_requests, prepaid_fully_promo_requests,
    prompt_tokens, cached_prompt_tokens, completion_tokens,
    prepaid_gross_credits, prepaid_promo_credits)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(`+bucketCol+`, account_id, model, funding, unlimited_applied) DO UPDATE SET
    requests = requests + excluded.requests,
    prepaid_gross_positive_requests = prepaid_gross_positive_requests + excluded.prepaid_gross_positive_requests,
    prepaid_fully_promo_requests = prepaid_fully_promo_requests + excluded.prepaid_fully_promo_requests,
    prompt_tokens = prompt_tokens + excluded.prompt_tokens,
    cached_prompt_tokens = cached_prompt_tokens + excluded.cached_prompt_tokens,
    completion_tokens = completion_tokens + excluded.completion_tokens,
    prepaid_gross_credits = prepaid_gross_credits + excluded.prepaid_gross_credits,
    prepaid_promo_credits = prepaid_promo_credits + excluded.prepaid_promo_credits`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for k, d := range m {
		if _, err := stmt.ExecContext(ctx, k.bucket, k.account, k.model, k.funding, k.unlimited,
			d.requests, d.grossPos, d.fullPromo, d.prompt, d.cached, d.completion, d.gross, d.promo); err != nil {
			return fmt.Errorf("routed charge rollups: upsert %s: %w", table, err)
		}
	}
	return nil
}

// BackfillRoutedChargeRollupsStep runs one bounded maintenance step:
//  1. If force_rebuild = 1, executes an O(1) reset.
//  2. While backfill_complete = 0, processes one charge_id batch (Phase A) or
//     one promo_id batch (Phase B) via s.reader() and commits aggregated bucket
//     deltas in one short maintenanceTransact write tx.
//  3. Otherwise, drains one bounded batch of routed_charge_promo_pending.
//
// Returns more = true when additional immediate work remains.
func (s *Store) BackfillRoutedChargeRollupsStep(ctx context.Context) (more bool, err error) {
	rd := s.reader()
	force, err := getRCRMetaTx(ctx, rd, "force_rebuild")
	if err != nil {
		return false, err
	}
	if force != 0 {
		triggers := routedChargeRollupTriggers()
		err = s.maintenanceTransact(ctx, func(ctx context.Context, conn *sql.Conn) error {
			f, err := getRCRMetaTx(ctx, conn, "force_rebuild")
			if err != nil || f == 0 {
				return err
			}
			highCharge, highPromo, complete, err := resetRoutedChargeRollupsTx(ctx, conn, triggers)
			if err != nil {
				return err
			}
			more = !complete
			log.Printf("routed charge rollups: force_rebuild reset complete (charge_id<=%d promo_id<=%d complete=%t)", highCharge, highPromo, complete)
			return nil
		})
		if errors.Is(err, errEarningsRollupLockBusy) {
			return true, nil
		}
		return more, err
	}

	complete, err := getRCRMetaTx(ctx, rd, "backfill_complete")
	if err != nil {
		return false, err
	}
	if complete == 0 {
		more, err = s.backfillRoutedChargeRollupsBatch(ctx)
		if errors.Is(err, errEarningsRollupLockBusy) || errors.Is(err, errEarningsRollupMoved) {
			return true, nil
		}
		return more, err
	}

	drained, hitLimit, orphans, anomaly, err := s.drainRoutedChargePromoPendingBatch(ctx)
	if errors.Is(err, errEarningsRollupLockBusy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if drained > 0 {
		log.Printf("routed charge rollups: drained %d pending promo deltas", drained)
	}
	if orphans > 0 {
		log.Printf("routed charge rollups: %d unmatched orphan row(s) in routed_charge_promo_pending", orphans)
	}
	return anomaly || (drained > 0 && hitLimit), nil
}

// BackfillRoutedChargeRollupsSync runs BackfillRoutedChargeRollupsStep until no
// immediate work remains (useful for tests and offline operator runs).
func (s *Store) BackfillRoutedChargeRollupsSync(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		more, err := s.BackfillRoutedChargeRollupsStep(ctx)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

func (s *Store) backfillRoutedChargeRollupsBatch(ctx context.Context) (bool, error) {
	rd := s.reader()
	var epoch, chargeHigh, chargeCursor, promoHigh, promoCursor int64
	if err := rd.QueryRowContext(ctx, `
SELECT COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'backfill_epoch'), 0),
       COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'backfill_high_id'), 0),
       COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'backfill_cursor_id'), 0),
       COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'backfill_promo_high_id'), 0),
       COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'backfill_promo_cursor_id'), 0)`).Scan(
		&epoch, &chargeHigh, &chargeCursor, &promoHigh, &promoCursor); err != nil {
		return false, fmt.Errorf("routed charge rollups: read backfill state: %w", err)
	}

	hourly := map[rcrBucketKey]rcrBucketDelta{}
	daily := map[rcrBucketKey]rcrBucketDelta{}

	// Phase A: sequential charge_id keyset batch over routed_billing_charges.
	if chargeCursor < chargeHigh {
		batch := rcrBackfillChargeBatch
		if batch <= 0 {
			batch = defaultRCRBackfillChargeBatch
		}
		rows, err := rd.QueryContext(ctx, `
SELECT charge_id, substr(charged_at, 1, 13), substr(charged_at, 1, 10),
       account_id, COALESCE(NULLIF(normalized_model, ''), model),
       funding, unlimited_applied,
       prompt_tokens, cached_prompt_tokens, completion_tokens, gross_credits
  FROM routed_billing_charges
 WHERE charge_id > ? AND charge_id <= ?
 ORDER BY charge_id
 LIMIT ?`, chargeCursor, chargeHigh, batch)
		if err != nil {
			return false, fmt.Errorf("routed charge rollups: read charge batch: %w", err)
		}
		n := 0
		lastID := chargeCursor
		for rows.Next() {
			var hour, day, acct, model, funding string
			var unl int
			var pt, ct, ot, gross int64
			if err := rows.Scan(&lastID, &hour, &day, &acct, &model, &funding, &unl, &pt, &ct, &ot, &gross); err != nil {
				_ = rows.Close()
				return false, err
			}
			n++
			d := rcrBucketDelta{requests: 1, prompt: pt, cached: ct, completion: ot}
			if funding == RoutedFundingPrepaid {
				d.gross = gross
				if gross > 0 {
					d.grossPos = 1
				}
			}
			if err := addRCRDelta(hourly, rcrBucketKey{hour, acct, model, funding, unl}, d); err != nil {
				_ = rows.Close()
				return false, err
			}
			if err := addRCRDelta(daily, rcrBucketKey{day, acct, model, funding, unl}, d); err != nil {
				_ = rows.Close()
				return false, err
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		_ = rows.Close()
		nextCursor := lastID
		if n < batch || lastID >= chargeHigh {
			nextCursor = chargeHigh
		}
		markComplete := nextCursor >= chargeHigh && promoCursor >= promoHigh
		err = s.maintenanceTransact(ctx, func(ctx context.Context, conn *sql.Conn) error {
			curEpoch, err := getRCRMetaTx(ctx, conn, "backfill_epoch")
			if err != nil {
				return err
			}
			curCursor, err := getRCRMetaTx(ctx, conn, "backfill_cursor_id")
			if err != nil {
				return err
			}
			if curEpoch != epoch || curCursor != chargeCursor {
				return errEarningsRollupMoved
			}
			if err := applyRCRDeltaMapTx(ctx, conn, "routed_charge_hourly_rollup", "hour_utc", hourly); err != nil {
				return err
			}
			if err := applyRCRDeltaMapTx(ctx, conn, "routed_charge_daily_rollup", "day_utc", daily); err != nil {
				return err
			}
			if err := setRCRMetaTx(ctx, conn, "backfill_cursor_id", nextCursor); err != nil {
				return err
			}
			if markComplete {
				if err := setRCRMetaTx(ctx, conn, "backfill_complete", 1); err != nil {
					return err
				}
				log.Printf("routed charge rollups: backfill complete (charge_id<=%d promo_id<=%d)", chargeHigh, promoHigh)
			}
			return nil
		})
		// Return true even when markComplete flipped to 1 so the very next step
		// drains any routed_charge_promo_pending rows written during backfill.
		return true, err
	}

	// Phase B: promo_id keyset batch over promo_credit_charges seeking routed
	// charges by UNIQUE request_id. Only rows with charge_id <= chargeHigh are
	// folded here; newer rows are tracked live by CloseRoutedHold / triggers.
	if promoCursor < promoHigh {
		batch := rcrBackfillPromoBatch
		if batch <= 0 {
			batch = defaultRCRBackfillPromoBatch
		}
		rows, err := rd.QueryContext(ctx, `
SELECT p.id, p.source_type, p.promo_credits
  FROM promo_credit_charges p
 WHERE p.id > ? AND p.id <= ?
 ORDER BY p.id
 LIMIT ?`, promoCursor, promoHigh, batch)
		if err != nil {
			return false, fmt.Errorf("routed charge rollups: read promo batch: %w", err)
		}
		n := 0
		lastID := promoCursor
		var candidateIDs []any
		for rows.Next() {
			var id, promo int64
			var src string
			if err := rows.Scan(&id, &src, &promo); err != nil {
				_ = rows.Close()
				return false, err
			}
			n++
			lastID = id
			if src == "routed" && promo > 0 {
				candidateIDs = append(candidateIDs, id)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		_ = rows.Close()

		// Fetch joined deltas in chunks so bound parameter counts stay bounded.
		const joinChunk = 500
		for start := 0; start < len(candidateIDs); start += joinChunk {
			end := min(start+joinChunk, len(candidateIDs))
			chunk := candidateIDs[start:end]
			marks := strings.Repeat("?,", len(chunk)-1) + "?"
			args := append(append([]any{}, chunk...), chargeHigh)
			jrows, err := rd.QueryContext(ctx, `
SELECT substr(r.charged_at, 1, 13), substr(r.charged_at, 1, 10),
       r.account_id, COALESCE(NULLIF(r.normalized_model, ''), r.model),
       r.funding, r.unlimited_applied,
       r.gross_credits, p.promo_credits
  FROM promo_credit_charges p
 CROSS JOIN routed_billing_charges r
 WHERE p.id IN (`+marks+`)
   AND r.account_id = p.account_id AND r.request_id = p.request_id
   AND r.charge_id <= ? AND r.funding = 'prepaid'`, args...)
			if err != nil {
				return false, fmt.Errorf("routed charge rollups: join promo batch: %w", err)
			}
			for jrows.Next() {
				var hour, day, acct, model, funding string
				var unl int
				var gross, promo int64
				if err := jrows.Scan(&hour, &day, &acct, &model, &funding, &unl, &gross, &promo); err != nil {
					_ = jrows.Close()
					return false, err
				}
				capped := min(promo, gross)
				var full int64
				if gross > 0 && promo >= gross {
					full = 1
				}
				d := rcrBucketDelta{fullPromo: full, promo: capped}
				if err := addRCRDelta(hourly, rcrBucketKey{hour, acct, model, funding, unl}, d); err != nil {
					_ = jrows.Close()
					return false, err
				}
				if err := addRCRDelta(daily, rcrBucketKey{day, acct, model, funding, unl}, d); err != nil {
					_ = jrows.Close()
					return false, err
				}
			}
			if err := jrows.Err(); err != nil {
				_ = jrows.Close()
				return false, err
			}
			_ = jrows.Close()
		}

		nextPromo := lastID
		if n < batch || lastID >= promoHigh {
			nextPromo = promoHigh
		}
		markComplete := nextPromo >= promoHigh
		err = s.maintenanceTransact(ctx, func(ctx context.Context, conn *sql.Conn) error {
			curEpoch, err := getRCRMetaTx(ctx, conn, "backfill_epoch")
			if err != nil {
				return err
			}
			curPromo, err := getRCRMetaTx(ctx, conn, "backfill_promo_cursor_id")
			if err != nil {
				return err
			}
			if curEpoch != epoch || curPromo != promoCursor {
				return errEarningsRollupMoved
			}
			if err := applyRCRDeltaMapTx(ctx, conn, "routed_charge_hourly_rollup", "hour_utc", hourly); err != nil {
				return err
			}
			if err := applyRCRDeltaMapTx(ctx, conn, "routed_charge_daily_rollup", "day_utc", daily); err != nil {
				return err
			}
			if err := setRCRMetaTx(ctx, conn, "backfill_promo_cursor_id", nextPromo); err != nil {
				return err
			}
			if markComplete {
				if err := setRCRMetaTx(ctx, conn, "backfill_complete", 1); err != nil {
					return err
				}
				log.Printf("routed charge rollups: backfill complete (charge_id<=%d promo_id<=%d)", chargeHigh, promoHigh)
			}
			return nil
		})
		// Return true even when markComplete flipped to 1 so the very next step
		// drains any routed_charge_promo_pending rows written during backfill.
		return true, err
	}

	// Both watermarks already satisfied; flip backfill_complete.
	err := s.maintenanceTransact(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return setRCRMetaTx(ctx, conn, "backfill_complete", 1)
	})
	return false, err
}

// drainRoutedChargePromoPendingBatch folds up to rcrPendingDrainBatch rows
// from routed_charge_promo_pending into both rollups using a single read join
// and deletes only the exact drained promo_ids by primary key inside a short
// maintenanceTransact write tx. Anomalous rows where p.gross_credits !=
// r.gross_credits or p.promo_credits > r.gross_credits trigger force_rebuild.
func (s *Store) drainRoutedChargePromoPendingBatch(ctx context.Context) (drained int, hitLimit bool, orphans int, anomaly bool, err error) {
	batch := rcrPendingDrainBatch
	if batch <= 0 {
		batch = defaultRCRPendingDrainBatch
	}
	rd := s.reader()
	rows, err := rd.QueryContext(ctx, `
SELECT pd.promo_id, pd.delta_promo, pd.delta_full,
       r.charge_id, substr(r.charged_at, 1, 13), substr(r.charged_at, 1, 10),
       r.account_id, COALESCE(NULLIF(r.normalized_model, ''), r.model),
       r.funding, r.unlimited_applied, r.gross_credits,
       p.gross_credits, p.promo_credits
  FROM routed_charge_promo_pending pd
  LEFT JOIN promo_credit_charges p ON p.id = pd.promo_id
  LEFT JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
 ORDER BY pd.promo_id
 LIMIT ?`, batch)
	if err != nil {
		return 0, false, 0, false, fmt.Errorf("routed charge rollups: scan pending: %w", err)
	}
	type pendingItem struct {
		promoID, deltaPromo, deltaFull int64
	}
	var toDelete []pendingItem
	hourly := map[rcrBucketKey]rcrBucketDelta{}
	daily := map[rcrBucketKey]rcrBucketDelta{}
	scanned := 0
	for rows.Next() {
		var item pendingItem
		var chargeID, rGross, pGross, pPromo sql.NullInt64
		var hour, day, acct, model, funding sql.NullString
		var unl sql.NullInt64
		if err := rows.Scan(&item.promoID, &item.deltaPromo, &item.deltaFull,
			&chargeID, &hour, &day, &acct, &model, &funding, &unl, &rGross, &pGross, &pPromo); err != nil {
			_ = rows.Close()
			return 0, false, 0, false, err
		}
		scanned++
		if !chargeID.Valid {
			orphans++
			continue
		}
		if pGross.Int64 != rGross.Int64 || pPromo.Int64 > rGross.Int64 {
			anomaly = true
			continue
		}
		toDelete = append(toDelete, item)
		if funding.String == RoutedFundingPrepaid {
			d := rcrBucketDelta{fullPromo: item.deltaFull, promo: item.deltaPromo}
			if err := addRCRDelta(hourly, rcrBucketKey{hour.String, acct.String, model.String, funding.String, int(unl.Int64)}, d); err != nil {
				_ = rows.Close()
				return 0, false, 0, false, err
			}
			if err := addRCRDelta(daily, rcrBucketKey{day.String, acct.String, model.String, funding.String, int(unl.Int64)}, d); err != nil {
				_ = rows.Close()
				return 0, false, 0, false, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, false, 0, false, err
	}
	_ = rows.Close()
	if !anomaly && len(toDelete) == 0 {
		return 0, scanned == batch, orphans, false, nil
	}
	err = s.maintenanceTransact(ctx, func(ctx context.Context, conn *sql.Conn) error {
		if anomaly {
			log.Printf("routed charge rollups: promo/charge mismatch detected during pending drain; flagging force_rebuild")
			return setRCRMetaTx(ctx, conn, "force_rebuild", 1)
		}
		if err := applyRCRDeltaMapTx(ctx, conn, "routed_charge_hourly_rollup", "hour_utc", hourly); err != nil {
			return err
		}
		if err := applyRCRDeltaMapTx(ctx, conn, "routed_charge_daily_rollup", "day_utc", daily); err != nil {
			return err
		}
		// Delete only rows whose deltas still match what we applied; if a
		// concurrent UPDATE modified a row since our read snapshot, roll back
		// this small batch so the next step retries atomically.
		delStmt, err := conn.PrepareContext(ctx, `
DELETE FROM routed_charge_promo_pending
 WHERE promo_id = ? AND delta_promo = ? AND delta_full = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = delStmt.Close() }()
		for _, item := range toDelete {
			res, err := delStmt.ExecContext(ctx, item.promoID, item.deltaPromo, item.deltaFull)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errEarningsRollupMoved
			}
		}
		return nil
	})
	if errors.Is(err, errEarningsRollupMoved) {
		return 0, true, orphans, false, nil
	}
	if err != nil {
		return 0, false, orphans, false, err
	}
	return len(toDelete), scanned == batch, orphans, anomaly, nil
}

// applyRoutedChargePromoRollupTx applies a freshly settled routed promo charge
// to both rollups inside CloseRoutedHold's transaction using the promoID
// returned by settlePromoHoldWithIDTx, cancelling rcr1_pcc_ins's pending marker
// with a single conditional DELETE on the common path.
func applyRoutedChargePromoRollupTx(
	ctx context.Context,
	conn *sql.Conn,
	chargedAt, accountID, normalizedModel, rawModel, funding string,
	unlimitedApplied int,
	promoID int64,
	promoPreexisted bool,
	grossCredits, promoCharge int64,
) error {
	if promoCharge <= 0 || funding != RoutedFundingPrepaid {
		return nil
	}
	if promoPreexisted {
		// Pre-existing promo row on an append-only routed request_id should be
		// impossible; flag a clean rebuild instead of risking residual drift.
		return setRCRMetaTx(ctx, conn, "force_rebuild", 1)
	}
	if len(chargedAt) < 13 {
		return fmt.Errorf("routed charge rollups: invalid charged_at %q", chargedAt)
	}
	model := normalizedModel
	if model == "" {
		model = rawModel
	}
	capped := min(promoCharge, grossCredits)
	var fullPromo int64
	if grossCredits > 0 && promoCharge >= grossCredits {
		fullPromo = 1
	}
	hourUTC := chargedAt[:13]
	dayUTC := chargedAt[:10]
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_hourly_rollup (
    hour_utc, account_id, model, funding, unlimited_applied,
    prepaid_fully_promo_requests, prepaid_promo_credits
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(hour_utc, account_id, model, funding, unlimited_applied) DO UPDATE SET
    prepaid_fully_promo_requests = prepaid_fully_promo_requests + excluded.prepaid_fully_promo_requests,
    prepaid_promo_credits = prepaid_promo_credits + excluded.prepaid_promo_credits`,
		hourUTC, accountID, model, funding, unlimitedApplied, fullPromo, capped); err != nil {
		return fmt.Errorf("routed charge rollups: apply promo hourly: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_daily_rollup (
    day_utc, account_id, model, funding, unlimited_applied,
    prepaid_fully_promo_requests, prepaid_promo_credits
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(day_utc, account_id, model, funding, unlimited_applied) DO UPDATE SET
    prepaid_fully_promo_requests = prepaid_fully_promo_requests + excluded.prepaid_fully_promo_requests,
    prepaid_promo_credits = prepaid_promo_credits + excluded.prepaid_promo_credits`,
		dayUTC, accountID, model, funding, unlimitedApplied, fullPromo, capped); err != nil {
		return fmt.Errorf("routed charge rollups: apply promo daily: %w", err)
	}
	res, err := conn.ExecContext(ctx, `
DELETE FROM routed_charge_promo_pending
 WHERE promo_id = ? AND delta_promo = ? AND delta_full = ?`, promoID, capped, fullPromo)
	if err != nil {
		return fmt.Errorf("routed charge rollups: delete pending promo: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 1 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE routed_charge_promo_pending
   SET delta_promo = delta_promo - ?,
       delta_full = delta_full - ?
 WHERE promo_id = ?`, capped, fullPromo, promoID); err != nil {
		return fmt.Errorf("routed charge rollups: adjust pending promo: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
DELETE FROM routed_charge_promo_pending
 WHERE promo_id = ? AND delta_promo = 0 AND delta_full = 0`, promoID); err != nil {
		return fmt.Errorf("routed charge rollups: cleanup pending promo: %w", err)
	}
	return nil
}

// PruneRoutedChargeHourlyRollupBatch deletes up to rcrPruneBatch rows from
// routed_charge_hourly_rollup strictly older than cutoffHourUTC (leaving
// routed_charge_daily_rollup intact for historical reporting).
func (s *Store) PruneRoutedChargeHourlyRollupBatch(ctx context.Context, cutoffHourUTC string) (int64, error) {
	limit := rcrPruneBatch
	if limit <= 0 {
		limit = defaultRCRPruneBatch
	}
	var deleted int64
	err := s.maintenanceTransact(ctx, func(ctx context.Context, conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
DELETE FROM routed_charge_hourly_rollup
 WHERE (hour_utc, account_id, model, funding, unlimited_applied) IN (
     SELECT hour_utc, account_id, model, funding, unlimited_applied
       FROM routed_charge_hourly_rollup
      WHERE hour_utc < ?
      ORDER BY hour_utc
      LIMIT ?
 )`, cutoffHourUTC, limit)
		if err != nil {
			return fmt.Errorf("routed charge rollups: prune hourly: %w", err)
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	if errors.Is(err, errEarningsRollupLockBusy) {
		return 0, nil
	}
	return deleted, err
}

// RoutedChargeRollupDrift reports rollup health and parity status.
type RoutedChargeRollupDrift struct {
	MissingTriggers  int
	ForceRebuild     bool
	BackfillComplete bool
	PendingRows      int64
	DriftedDays      int64
}

// CheckRoutedChargeRollups verifies trigger installation, meta flags, pending
// queue depth, and daily rollup totals against routed_billing_charges +
// promo_credit_charges inside bounded read-only snapshots.
func (s *Store) CheckRoutedChargeRollups(ctx context.Context) (RoutedChargeRollupDrift, error) {
	var out RoutedChargeRollupDrift
	all := routedChargeRollupTriggers()
	tx, err := s.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, fmt.Errorf("routed charge rollups check: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	installed, err := installedPrepaidLedgerTriggers(ctx, tx, all)
	if err != nil {
		return out, err
	}
	out.MissingTriggers = len(all) - installed
	force, err := getRCRMetaTx(ctx, tx, "force_rebuild")
	if err != nil {
		return out, err
	}
	out.ForceRebuild = force != 0
	complete, err := getRCRMetaTx(ctx, tx, "backfill_complete")
	if err != nil {
		return out, err
	}
	out.BackfillComplete = complete == 1
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_charge_promo_pending`).Scan(&out.PendingRows); err != nil {
		return out, fmt.Errorf("routed charge rollups check: count pending: %w", err)
	}
	if !out.BackfillComplete || out.ForceRebuild || out.PendingRows > 0 {
		return out, nil
	}
	// Compare recent daily rollup totals (yesterday and today UTC) against raw
	// source rows using idx_routed_charges_charged_at so the check stays bounded
	// and releases the WAL snapshot quickly even at 300k req/day.
	cutoff := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	var dayRows *sql.Rows
	dayRows, err = tx.QueryContext(ctx, `
SELECT d.day_utc,
       SUM(d.requests),
       SUM(d.prepaid_gross_credits),
       SUM(d.prepaid_promo_credits)
  FROM routed_charge_daily_rollup d
 WHERE d.day_utc >= ?
 GROUP BY d.day_utc`, cutoff)
	if err != nil {
		return out, err
	}
	type dayTotals struct{ req, gross, promo int64 }
	got := map[string]dayTotals{}
	for dayRows.Next() {
		var day string
		var dt dayTotals
		if err := dayRows.Scan(&day, &dt.req, &dt.gross, &dt.promo); err != nil {
			_ = dayRows.Close()
			return out, err
		}
		got[day] = dt
	}
	if err := dayRows.Err(); err != nil {
		_ = dayRows.Close()
		return out, err
	}
	_ = dayRows.Close()

	// Compare per-day using a direct aggregate bounded to cutoff.
	wantRows, err := tx.QueryContext(ctx, `
SELECT substr(r.charged_at, 1, 10) AS day,
       COUNT(*),
       COALESCE(SUM(CASE WHEN r.funding = 'prepaid' THEN r.gross_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN r.funding = 'prepaid' THEN MIN(COALESCE(p.promo_credits, 0), r.gross_credits) ELSE 0 END), 0)
  FROM routed_billing_charges r
  LEFT JOIN promo_credit_charges p
    ON r.funding = 'prepaid' AND r.gross_credits > 0
   AND p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
 WHERE r.charged_at >= ?
 GROUP BY 1`, cutoff)
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for wantRows.Next() {
		var day string
		var wt dayTotals
		if err := wantRows.Scan(&day, &wt.req, &wt.gross, &wt.promo); err != nil {
			_ = wantRows.Close()
			return out, err
		}
		seen[day] = true
		if got[day] != wt {
			out.DriftedDays++
		}
	}
	if err := wantRows.Err(); err != nil {
		_ = wantRows.Close()
		return out, err
	}
	_ = wantRows.Close()
	for day, dt := range got {
		if !seen[day] && (dt.req != 0 || dt.gross != 0 || dt.promo != 0) {
			out.DriftedDays++
		}
	}
	return out, nil
}

// RunRoutedChargeRollupMaintenance drives chunked backfill and pending drains,
// runs a periodic read-only drift check, and prunes hourly rollup rows older
// than routedChargeHourlyRetentionDays in bounded batches until ctx ends.
func (s *Store) RunRoutedChargeRollupMaintenance(ctx context.Context, stepDelay, checkDelay, checkInterval time.Duration) {
	if stepDelay <= 0 {
		stepDelay = 25 * time.Millisecond
	}
	if checkInterval <= 0 {
		checkInterval = 24 * time.Hour
	}
	idle := rcrIdleInterval
	if idle <= 0 {
		idle = defaultRCRIdleInterval
	}
	stepTimer := time.NewTimer(0)
	defer stepTimer.Stop()
	checkTimer := time.NewTimer(checkDelay)
	defer checkTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stepTimer.C:
			more, err := s.BackfillRoutedChargeRollupsStep(ctx)
			if err != nil && ctx.Err() == nil {
				log.Printf("routed charge rollups maintenance: error: %v", err)
			}
			if more {
				stepTimer.Reset(stepDelay)
			} else {
				stepTimer.Reset(idle)
			}
		case <-checkTimer.C:
			started := time.Now()
			checkCtx, cancel := context.WithTimeout(ctx, routedChargeRollupCheckTimeout)
			drift, err := s.CheckRoutedChargeRollups(checkCtx)
			cancel()
			switch {
			case err != nil && ctx.Err() != nil:
				return
			case err != nil:
				log.Printf("routed charge rollups check: error: %v", err)
			case drift.MissingTriggers > 0 || drift.ForceRebuild || !drift.BackfillComplete || drift.PendingRows > 0 || drift.DriftedDays > 0:
				log.Printf("routed charge rollups check: ATTENTION missing_triggers=%d force_rebuild=%t backfill_complete=%t pending=%d drifted_days=%d took=%s",
					drift.MissingTriggers, drift.ForceRebuild, drift.BackfillComplete, drift.PendingRows, drift.DriftedDays, time.Since(started).Round(time.Millisecond))
			default:
				log.Printf("routed charge rollups check: ok took=%s", time.Since(started).Round(time.Millisecond))
			}
			cutoff := time.Now().UTC().AddDate(0, 0, -routedChargeHourlyRetentionDays).Format("2006-01-02T15")
			if pruned, pErr := s.PruneRoutedChargeHourlyRollupBatch(ctx, cutoff); pErr != nil && ctx.Err() == nil {
				log.Printf("routed charge rollups prune: error: %v", pErr)
			} else if pruned > 0 {
				log.Printf("routed charge rollups prune: removed %d hourly rows older than %s", pruned, cutoff)
			}
			checkTimer.Reset(checkInterval)
		}
	}
}
