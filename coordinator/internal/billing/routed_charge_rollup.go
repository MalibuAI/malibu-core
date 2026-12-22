package billing

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"
)

// Incremental hourly and daily rollups of routed_billing_charges (net of
// promo_credit_charges) backing /admin/explorer/sales and
// /admin/explorer/plans-usage so both stay well under explorer.query_timeout_ms
// at 10M+ routed charge rows.
//
// Design mirrors prepaid_ledger_totals:
//   - AFTER triggers on routed_billing_charges keep all request, token, and
//     prepaid-gross columns in routed_charge_hourly_rollup and
//     routed_charge_daily_rollup in the same write transaction, touching only
//     NEW/OLD and the rollup tables (never another source table, so SQLite
//     table-rebuild RENAME migrations keep working).
//   - CloseRoutedHold writes promo_credit_charges after inserting the routed
//     charge row, so it calls applyRoutedChargePromoRollupTx in the same
//     transaction to apply the promo offset and remove the pending marker.
//   - AFTER triggers on promo_credit_charges (when source_type = 'routed' and
//     promo_credits <> 0, or on UPDATE touching 'routed') enqueue deltas in
//     routed_charge_promo_pending without referencing routed_billing_charges.
//     In steady state routed_charge_promo_pending is empty; any rows written by
//     raw SQL inserts or a rolled-back binary remain immediately visible to
//     explorer readers and are drained on the next startup.
//   - All numeric rollup columns CHECK(typeof(col) = 'integer') so overflow
//     fails the write instead of silently promoting to REAL.
//   - Triggers are versioned by name (rcr1_*); startup rebuilds from the source
//     tables whenever any trigger is missing, version differs, or force_rebuild
//     is set in routed_charge_rollup_meta.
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

// routedChargeRollupVersion names the trigger set below. Bump whenever a
// trigger body changes so startup rebuilds the rollups.
const routedChargeRollupVersion = 1

var routedChargeRollupIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_routed_charges_account_charged_at ON routed_billing_charges(account_id, charged_at)`,
	`CREATE INDEX IF NOT EXISTS idx_media_charges_charged_at ON media_billing_charges(charged_at)`,
}

var routedChargeRollupSourceTables = []string{
	"routed_billing_charges",
	"media_billing_charges",
	"promo_credit_charges",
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
	pccDelta := func(idExpr, dPromo, dFull string) string {
		return `INSERT INTO routed_charge_promo_pending (promo_id, delta_promo, delta_full)
VALUES (` + idExpr + `, ` + dPromo + `, ` + dFull + `)
ON CONFLICT(promo_id) DO UPDATE SET
    delta_promo = delta_promo + excluded.delta_promo,
    delta_full = delta_full + excluded.delta_full;
DELETE FROM routed_charge_promo_pending
 WHERE promo_id = ` + idExpr + ` AND delta_promo = 0 AND delta_full = 0;`
	}
	promoDiff := "(" + rcrPromoExpr("NEW") + " - " + rcrPromoExpr("OLD") + ")"
	fullDiff := "(" + rcrFullPromoExpr("NEW") + " - " + rcrFullPromoExpr("OLD") + ")"

	return []plTrigger{
		{v + "rbc_ins", "routed_billing_charges", "INSERT", "", rbcAdd("NEW", 1)},
		{v + "rbc_upd", "routed_billing_charges", "UPDATE",
			"OLD.charged_at IS NOT NEW.charged_at OR OLD.account_id IS NOT NEW.account_id OR " +
				rcrModelExpr("OLD") + " IS NOT " + rcrModelExpr("NEW") +
				" OR OLD.funding IS NOT NEW.funding OR OLD.unlimited_applied IS NOT NEW.unlimited_applied" +
				" OR OLD.prompt_tokens IS NOT NEW.prompt_tokens OR OLD.cached_prompt_tokens IS NOT NEW.cached_prompt_tokens" +
				" OR OLD.completion_tokens IS NOT NEW.completion_tokens OR OLD.gross_credits IS NOT NEW.gross_credits",
			rbcAdd("OLD", -1) + "\n" + rbcAdd("NEW", 1)},
		{v + "rbc_upd_key", "routed_billing_charges", "UPDATE",
			"OLD.account_id IS NOT NEW.account_id OR OLD.request_id IS NOT NEW.request_id" +
				" OR OLD.charged_at IS NOT NEW.charged_at OR " + rcrModelExpr("OLD") + " IS NOT " + rcrModelExpr("NEW") +
				" OR OLD.funding IS NOT NEW.funding OR OLD.unlimited_applied IS NOT NEW.unlimited_applied",
			setForceRebuild},
		{v + "rbc_del", "routed_billing_charges", "DELETE", "", rbcAdd("OLD", -1)},

		{v + "pcc_ins", "promo_credit_charges", "INSERT",
			"NEW.source_type = 'routed' AND NEW.promo_credits <> 0",
			pccDelta("NEW.id", "NEW.promo_credits", rcrFullPromoExpr("NEW"))},
		{v + "pcc_upd", "promo_credit_charges", "UPDATE",
			"(OLD.source_type = 'routed' OR NEW.source_type = 'routed') AND OLD.id IS NEW.id AND OLD.account_id IS NEW.account_id AND OLD.request_id IS NEW.request_id AND (" + promoDiff + " <> 0 OR " + fullDiff + " <> 0)",
			pccDelta("NEW.id", promoDiff, fullDiff)},
		{v + "pcc_upd_key", "promo_credit_charges", "UPDATE",
			"(OLD.source_type = 'routed' OR NEW.source_type = 'routed') AND (OLD.id IS NOT NEW.id OR OLD.account_id IS NOT NEW.account_id OR OLD.request_id IS NOT NEW.request_id)",
			setForceRebuild},
		{v + "pcc_del", "promo_credit_charges", "DELETE",
			"OLD.source_type = 'routed' AND OLD.promo_credits <> 0",
			setForceRebuild},
	}
}

func (s *Store) ensureRoutedChargeRollups(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, routedChargeRollupSchema); err != nil {
		return fmt.Errorf("routed charge rollups: schema: %w", err)
	}
	for _, ddl := range routedChargeRollupIndexes {
		if _, err := s.db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("routed charge rollups: index: %w", err)
		}
	}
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
		present, err := routedChargeRollupTriggersPresent(ctx, conn, triggers)
		if err != nil {
			return err
		}
		if present {
			drained, err := drainRoutedChargePromoPendingTx(ctx, conn)
			if err != nil {
				return err
			}
			if drained > 0 {
				log.Printf("routed charge rollups: drained %d pending promo deltas", drained)
			}
			return nil
		}
		started := time.Now()
		hourlyRows, dailyRows, err := rebuildRoutedChargeRollupsTx(ctx, conn, triggers)
		if err != nil {
			return err
		}
		log.Printf("routed charge rollups: rebuilt v%d (hourly=%d daily=%d) in %s", routedChargeRollupVersion, hourlyRows, dailyRows, time.Since(started).Round(time.Millisecond))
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

func rebuildRoutedChargeRollupsTx(ctx context.Context, conn *sql.Conn, triggers []plTrigger) (hourlyRows, dailyRows int64, err error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name GLOB 'rcr[0-9]*_*'`)
	if err != nil {
		return 0, 0, fmt.Errorf("routed charge rollups: list old triggers: %w", err)
	}
	var old []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return 0, 0, err
		}
		old = append(old, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, 0, err
	}
	_ = rows.Close()
	for _, name := range old {
		if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+strings.ReplaceAll(name, `"`, `""`)+`"`); err != nil {
			return 0, 0, fmt.Errorf("routed charge rollups: drop trigger %s: %w", name, err)
		}
	}
	for _, tbl := range []string{"routed_charge_hourly_rollup", "routed_charge_daily_rollup", "routed_charge_promo_pending"} {
		if _, err := conn.ExecContext(ctx, `DELETE FROM `+tbl); err != nil {
			return 0, 0, fmt.Errorf("routed charge rollups: clear %s: %w", tbl, err)
		}
	}
	// Pass 1: single sequential scan of routed_billing_charges with no promo join.
	res, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_hourly_rollup (
    hour_utc, account_id, model, funding, unlimited_applied,
    requests, prepaid_gross_positive_requests, prepaid_fully_promo_requests,
    prompt_tokens, cached_prompt_tokens, completion_tokens,
    prepaid_gross_credits, prepaid_promo_credits
)
SELECT substr(charged_at, 1, 13),
       account_id,
       COALESCE(NULLIF(normalized_model, ''), model),
       funding,
       unlimited_applied,
       COUNT(*),
       SUM(CASE WHEN funding = 'prepaid' AND gross_credits > 0 THEN 1 ELSE 0 END),
       0,
       SUM(prompt_tokens),
       SUM(cached_prompt_tokens),
       SUM(completion_tokens),
       SUM(CASE WHEN funding = 'prepaid' THEN gross_credits ELSE 0 END),
       0
  FROM routed_billing_charges
 GROUP BY 1, 2, 3, 4, 5`)
	if err != nil {
		return 0, 0, fmt.Errorf("routed charge rollups: backfill hourly: %w", err)
	}
	hourlyRows, _ = res.RowsAffected()

	// Pass 2: drive from promo_credit_charges (promo_credits > 0) seeking
	// routed_billing_charges by UNIQUE request_id so zero-promo rows are skipped.
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_hourly_rollup (
    hour_utc, account_id, model, funding, unlimited_applied,
    prepaid_fully_promo_requests, prepaid_promo_credits
)
SELECT substr(r.charged_at, 1, 13),
       r.account_id,
       COALESCE(NULLIF(r.normalized_model, ''), r.model),
       r.funding,
       r.unlimited_applied,
       SUM(CASE WHEN r.gross_credits > 0 AND p.promo_credits >= r.gross_credits THEN 1 ELSE 0 END),
       SUM(MIN(p.promo_credits, r.gross_credits))
  FROM promo_credit_charges p
 CROSS JOIN routed_billing_charges r
 WHERE p.source_type = 'routed' AND p.promo_credits > 0
   AND r.account_id = p.account_id AND r.request_id = p.request_id
   AND r.funding = 'prepaid'
 GROUP BY 1, 2, 3, 4, 5
ON CONFLICT(hour_utc, account_id, model, funding, unlimited_applied) DO UPDATE SET
    prepaid_fully_promo_requests = prepaid_fully_promo_requests + excluded.prepaid_fully_promo_requests,
    prepaid_promo_credits = prepaid_promo_credits + excluded.prepaid_promo_credits`); err != nil {
		return 0, 0, fmt.Errorf("routed charge rollups: backfill hourly promos: %w", err)
	}

	// Pass 3: fold hourly rollup into daily rollup.
	res, err = conn.ExecContext(ctx, `
INSERT INTO routed_charge_daily_rollup (
    day_utc, account_id, model, funding, unlimited_applied,
    requests, prepaid_gross_positive_requests, prepaid_fully_promo_requests,
    prompt_tokens, cached_prompt_tokens, completion_tokens,
    prepaid_gross_credits, prepaid_promo_credits
)
SELECT substr(hour_utc, 1, 10),
       account_id, model, funding, unlimited_applied,
       SUM(requests),
       SUM(prepaid_gross_positive_requests),
       SUM(prepaid_fully_promo_requests),
       SUM(prompt_tokens),
       SUM(cached_prompt_tokens),
       SUM(completion_tokens),
       SUM(prepaid_gross_credits),
       SUM(prepaid_promo_credits)
  FROM routed_charge_hourly_rollup
 GROUP BY 1, 2, 3, 4, 5`)
	if err != nil {
		return 0, 0, fmt.Errorf("routed charge rollups: backfill daily: %w", err)
	}
	dailyRows, _ = res.RowsAffected()

	for _, t := range triggers {
		if _, err := conn.ExecContext(ctx, t.ddl()); err != nil {
			return 0, 0, fmt.Errorf("routed charge rollups: create trigger %s: %w", t.name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_rollup_meta (name, value) VALUES ('version', ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, routedChargeRollupVersion); err != nil {
		return 0, 0, fmt.Errorf("routed charge rollups: version: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM routed_charge_rollup_meta WHERE name = 'force_rebuild'`); err != nil {
		return 0, 0, fmt.Errorf("routed charge rollups: clear force_rebuild: %w", err)
	}
	return hourlyRows, dailyRows, nil
}

// drainRoutedChargePromoPendingTx folds any pending routed promo deltas whose
// routed_billing_charges row exists into both rollups and removes them from
// routed_charge_promo_pending. Returns the number of drained promo rows.
func drainRoutedChargePromoPendingTx(ctx context.Context, conn *sql.Conn) (int64, error) {
	var hasAny int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM routed_charge_promo_pending LIMIT 1)`).Scan(&hasAny); err != nil {
		return 0, fmt.Errorf("routed charge rollups: check pending: %w", err)
	}
	if hasAny == 0 {
		return 0, nil
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_hourly_rollup (
    hour_utc, account_id, model, funding, unlimited_applied,
    prepaid_fully_promo_requests, prepaid_promo_credits
)
SELECT substr(r.charged_at, 1, 13),
       r.account_id,
       COALESCE(NULLIF(r.normalized_model, ''), r.model),
       r.funding,
       r.unlimited_applied,
       SUM(pd.delta_full),
       SUM(pd.delta_promo)
  FROM routed_charge_promo_pending pd
  JOIN promo_credit_charges p ON p.id = pd.promo_id
  JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
 WHERE r.funding = 'prepaid'
 GROUP BY 1, 2, 3, 4, 5
ON CONFLICT(hour_utc, account_id, model, funding, unlimited_applied) DO UPDATE SET
    prepaid_fully_promo_requests = prepaid_fully_promo_requests + excluded.prepaid_fully_promo_requests,
    prepaid_promo_credits = prepaid_promo_credits + excluded.prepaid_promo_credits`); err != nil {
		return 0, fmt.Errorf("routed charge rollups: drain pending hourly: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_daily_rollup (
    day_utc, account_id, model, funding, unlimited_applied,
    prepaid_fully_promo_requests, prepaid_promo_credits
)
SELECT substr(r.charged_at, 1, 10),
       r.account_id,
       COALESCE(NULLIF(r.normalized_model, ''), r.model),
       r.funding,
       r.unlimited_applied,
       SUM(pd.delta_full),
       SUM(pd.delta_promo)
  FROM routed_charge_promo_pending pd
  JOIN promo_credit_charges p ON p.id = pd.promo_id
  JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
 WHERE r.funding = 'prepaid'
 GROUP BY 1, 2, 3, 4, 5
ON CONFLICT(day_utc, account_id, model, funding, unlimited_applied) DO UPDATE SET
    prepaid_fully_promo_requests = prepaid_fully_promo_requests + excluded.prepaid_fully_promo_requests,
    prepaid_promo_credits = prepaid_promo_credits + excluded.prepaid_promo_credits`); err != nil {
		return 0, fmt.Errorf("routed charge rollups: drain pending daily: %w", err)
	}
	res, err := conn.ExecContext(ctx, `
DELETE FROM routed_charge_promo_pending
 WHERE promo_id IN (
     SELECT pd.promo_id
       FROM routed_charge_promo_pending pd
       JOIN promo_credit_charges p ON p.id = pd.promo_id
       JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
 )`)
	if err != nil {
		return 0, fmt.Errorf("routed charge rollups: delete drained pending: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// applyRoutedChargePromoRollupTx applies a freshly settled routed promo charge
// to both rollups inside CloseRoutedHold's transaction and cancels the pending
// marker written by rcr1_pcc_ins so routed_charge_promo_pending stays empty.
func applyRoutedChargePromoRollupTx(
	ctx context.Context,
	conn *sql.Conn,
	chargedAt, accountID, normalizedModel, rawModel, funding string,
	unlimitedApplied int,
	requestID string,
	grossCredits, promoCharge int64,
) error {
	if promoCharge <= 0 || funding != RoutedFundingPrepaid {
		return nil
	}
	if len(chargedAt) < 13 {
		return fmt.Errorf("routed charge rollups: invalid charged_at %q", chargedAt)
	}
	var promoID int64
	if err := conn.QueryRowContext(ctx, `
SELECT id FROM promo_credit_charges
 WHERE account_id = ? AND request_id = ? AND source_type = 'routed'`,
		accountID, requestID).Scan(&promoID); err != nil {
		return fmt.Errorf("routed charge rollups: lookup promo id: %w", err)
	}
	model := normalizedModel
	if model == "" {
		model = rawModel
	}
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
		hourUTC, accountID, model, funding, unlimitedApplied, fullPromo, promoCharge); err != nil {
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
		dayUTC, accountID, model, funding, unlimitedApplied, fullPromo, promoCharge); err != nil {
		return fmt.Errorf("routed charge rollups: apply promo daily: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE routed_charge_promo_pending
   SET delta_promo = delta_promo - ?,
       delta_full = delta_full - ?
 WHERE promo_id = ?`, promoCharge, fullPromo, promoID); err != nil {
		return fmt.Errorf("routed charge rollups: clear pending promo: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
DELETE FROM routed_charge_promo_pending
 WHERE promo_id = ? AND delta_promo = 0 AND delta_full = 0`, promoID); err != nil {
		return fmt.Errorf("routed charge rollups: delete pending promo: %w", err)
	}
	return nil
}
