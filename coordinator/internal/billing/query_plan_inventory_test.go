package billing

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// Epic #355 query-plan gate for coordinator.db: every hot-path (admission,
// hold, charge, ledger and settlement write) and periodic (retention, rollup,
// sweep, settlement run) statement below must keep an indexed plan, both on
// the freshly migrated schema (production has no sqlite_stat1) and after
// ANALYZE over synthetic rows. A new hot or periodic statement belongs here;
// a new DELETE target fails TestQueryPlanInventoryCoordinatorDeleteTargets
// until it is listed.

var planSmallTables = map[string]string{
	"ledger_settlement_windows": "one row per settlement cadence window (weekly)",
	"allowance_process_leases":  "one row per coordinator process epoch",
}

var planBoundedIndexes = map[string]string{
	"idx_prepaid_holds_open":          "WHERE status <> 'charged': prepaid holds not yet charged (in flight)",
	"idx_routed_holds_active_created": "WHERE status = 'active': open routed holds only",
	"idx_saoj_pending":                "WHERE materialized_at_utc IS NULL AND poisoned_at_utc IS NULL: the unmaterialized backlog",
	"idx_saoj_poisoned_all":           "WHERE poisoned_at_utc IS NOT NULL: poisoned journal rows only",
	"idx_saoj_poisoned_open":          "WHERE poisoned and not acknowledged",
}

// planFinishedRows is the terminal lifecycle value of the status columns that
// partial indexes key on (see planFillAndAnalyze).
var planFinishedRows = map[string]map[string]any{
	"prepaid_holds":          {"status": "charged"},
	"routed_holds":           {"status": "closed"},
	"allowance_reservations": {"status": "closed"},
}

func planInventoryCoordinator() []planCase {
	return []planCase{
		// --- hot path: billing hot path and request log (hotpath.go) ---
		{name: "request_log attempt count", class: "hot", src: "hotpath.go",
			sql: `SELECT COUNT(*) FROM request_log WHERE account_id IS ? AND request_id = ?`, want: []string{"(request_id=?)"}},
		{name: "ledger credit exists", class: "hot", src: "hotpath.go",
			sql:  `SELECT 1 FROM ledger_request_credits WHERE request_id = ? AND attempt_n = ? AND provider_id = ? LIMIT 1`,
			want: []string{"(request_id=? AND attempt_n=? AND provider_id=?)"}},
		// --- hot path: prepaid admission and close (prepaid.go) ---
		{name: "prepaid balance", class: "hot", src: "prepaid.go",
			srcText: "`\nSELECT COALESCE((SELECT paid_credits FROM prepaid_balances WHERE account_id = ?1), 0),\n       COALESCE((SELECT spent_credits FROM prepaid_balances WHERE account_id = ?1), 0)\n     + MAX(\n           COALESCE((SELECT routed_prepaid_gross_credits - routed_promo_credits FROM prepaid_ledger_totals WHERE account_id = ?1), 0),\n           0\n       )\n     + MAX(\n           COALESCE((SELECT media_prepaid_gross_credits - media_promo_credits FROM prepaid_ledger_totals WHERE account_id = ?1), 0),\n           0\n       )\n     + MAX(\n           COALESCE((SELECT SUM(price_credits) FROM plan_fee_charges WHERE account_id = ?1 AND funding = 'balance'), 0)\n         - COALESCE((SELECT SUM(r.restore_credits) FROM plan_fee_revocations r\n                      JOIN plan_fee_charges c ON c.id = r.charge_id\n                     WHERE r.account_id = ?1 AND c.funding = 'balance'), 0),\n           0\n       ),\n       COALESCE((SELECT SUM(bound_credits) FROM prepaid_holds WHERE account_id = ?1 AND status <> 'charged'), 0)\n     + COALESCE((\n           SELECT SUM(MAX(rh.bound_credits - COALESCE(pch.bound_credits, 0), 0))\n             FROM routed_holds rh\n             LEFT JOIN promo_credit_holds pch\n               ON pch.account_id = rh.account_id\n              AND pch.request_id = rh.request_id\n              AND pch.source_type = 'routed'\n              AND pch.status <> 'charged'\n            WHERE rh.account_id = ?1 AND rh.funding = 'prepaid' AND rh.status = 'active'\n       ), 0)\n     + COALESCE((\n           SELECT SUM(MAX(mh.bound_credits - COALESCE(pch.bound_credits, 0), 0))\n             FROM media_holds mh\n             LEFT JOIN promo_credit_holds pch\n               ON pch.account_id = mh.account_id\n              AND pch.request_id = mh.request_id\n              AND pch.source_type = 'media'\n              AND pch.status <> 'charged'\n            WHERE mh.account_id = ?1 AND mh.funding = 'prepaid' AND mh.status = 'active'\n       ), 0),\n       COALESCE((SELECT granted_credits FROM promo_credit_balances WHERE account_id = ?1), 0),\n       COALESCE((SELECT spent_credits FROM promo_credit_balances WHERE account_id = ?1), 0),\n       COALESCE((SELECT SUM(bound_credits) FROM promo_credit_holds WHERE account_id = ?1 AND status <> 'charged'), 0),\n       CASE WHEN COALESCE((SELECT dispute_frozen FROM prepaid_stripe_customers WHERE account_id = ?1), 0) <> 0\n              OR EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE account_id = ?1 AND status = 'open')\n            THEN 1 ELSE 0 END,\n       COALESCE((SELECT clawback_owed_credits FROM prepaid_stripe_customers WHERE account_id = ?1), 0),\n       `+accountFrozenSQL"},
		{name: "prepaid admit hold lookup", class: "hot", src: "prepaid.go",
			srcText: "`\nSELECT status, bound_credits, EXISTS(SELECT 1 FROM ledger_request_credits lrc WHERE`+prepaidRequestRowsSQL+`)\n  FROM prepaid_holds WHERE account_id = ?1 AND request_id = ?2`"},
		{name: "allowance close ledger rows", class: "hot", src: "allowance_spend.go",
			sql: `SELECT lrc.request_id, lrc.attempt_n, lrc.provider_id, lrc.gross_credits, lrc.rewards_excluded
  FROM ledger_request_credits lrc
 WHERE lrc.request_id IN (
       SELECT rl.request_id FROM request_log rl
        WHERE rl.account_id = ? AND rl.external_request_id = ?)
 ORDER BY lrc.request_id, lrc.attempt_n, lrc.provider_id`},
		{name: "allowance routed balance", class: "hot", src: "allowance_spend.go",
			sql: `SELECT COALESCE((SELECT SUM(gross_credits) FROM routed_billing_charges WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance'), 0),
       COALESCE((SELECT SUM(bound_credits) FROM routed_holds WHERE account_id = ?1 AND day = ?2 AND funding = 'allowance' AND status = 'active'), 0)`,
			want: []string{"idx_routed_charges_account", "idx_routed_holds_account_status"}},
		// --- hot path: key budgets (key_budget.go) ---
		{name: "key open requests", class: "hot", src: "key_budget.go",
			sql:  `SELECT request_id FROM prepaid_request_keys WHERE account_id = ? AND key_id = ? AND open_hold = 1`,
			want: []string{"idx_prepaid_request_keys_open"}},
		{name: "request has open hold", class: "hot", src: "key_budget.go",
			sql: `SELECT EXISTS(SELECT 1 FROM prepaid_holds WHERE account_id = ?1 AND request_id = ?2 AND status <> 'charged') OR EXISTS(SELECT 1 FROM promo_credit_holds WHERE account_id = ?1 AND request_id = ?2 AND source_type = 'fleet' AND status <> 'charged') OR EXISTS(SELECT 1 FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid' AND rc.hold_id IS NULL) OR EXISTS(SELECT 1 FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid' AND mc.hold_id IS NULL)`},
		// --- hot path: routed holds, Unlimited and Pass admission ---
		{name: "unlimited admit open holds", class: "hot", src: "unlimited_plan.go",
			sql:  `SELECT max_prompt_tokens, max_output_tokens, unlimited_provisional_units FROM routed_holds WHERE account_id = ? AND unlimited_applied = 1 AND status = 'active' AND offline = 0`,
			want: []string{"(account_id=? AND status=?)"}},
		{name: "pass admit open holds", class: "hot", src: "pass_plan.go",
			sql:  `SELECT max_prompt_tokens, max_output_tokens FROM routed_holds WHERE account_id = ? AND status = 'active' AND pass_applied = 1 LIMIT ?`,
			want: []string{"(account_id=?"}},
		{name: "routed offline USDC held", class: "hot", src: "routed_billing.go",
			sql:  `SELECT COALESCE(SUM(MAX(rh.bound_credits - COALESCE(pch.bound_credits, 0), 0)), 0) FROM routed_holds rh LEFT JOIN promo_credit_holds pch ON pch.account_id = rh.account_id AND pch.request_id = rh.request_id AND pch.source_type = 'routed' AND pch.status <> 'charged' WHERE rh.account_id = ? AND rh.funding = 'prepaid' AND rh.status = 'active' AND rh.offline = 1`,
			want: []string{"(account_id=? AND status=? AND funding=?)"}},
		{name: "pass usage window", class: "hot", src: "pass_plan.go",
			sql:  `SELECT COALESCE(SUM(fair_use_units), 0), COALESCE(SUM(requests), 0) FROM pass_usage_hourly WHERE account_id = ? AND hour_bucket_ms >= ? AND hour_bucket_ms <= ?`,
			want: []string{"(account_id=? AND hour_bucket_ms>? AND hour_bucket_ms<?)"}},
		{name: "pass usage trim", class: "hot", src: "pass_plan.go",
			sql:  `DELETE FROM pass_usage_hourly WHERE rowid IN ( SELECT rowid FROM pass_usage_hourly WHERE account_id = ? AND hour_bucket_ms < ? LIMIT 64 )`,
			want: []string{"(account_id=? AND hour_bucket_ms<?)"}},
		{name: "unlimited usage trim", class: "hot", src: "unlimited_plan.go",
			sql: `DELETE FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms < ?`, want: []string{"(account_id=? AND hour_bucket_ms<?)"}},
		// --- hot path: settlement evidence writes ---
		{name: "route snapshot digest", class: "hot", src: "route_snapshot.go",
			sql:  `SELECT route_snapshot_digest FROM settlement_route_snapshots WHERE account_scope = ? AND request_id = ? AND attempt_n = ? AND provider_id = ?`,
			want: []string{"request_id=? AND attempt_n=? AND provider_id=?"}},
		{name: "attempt output overlap count", class: "hot", src: "settlement_output.go",
			sql: `
SELECT COUNT(*)
FROM settlement_attempt_outputs
WHERE account_scope = ?
  AND request_id = ?
  AND NOT (attempt_n = ? AND provider_id = ?)
  AND (
      NOT (output_prefix_end_byte <= ? OR output_prefix_start_byte >= ?)
      OR output_hash = ?
      OR (attempt_n < ? AND output_prefix_start_byte > ?)
      OR (attempt_n > ? AND output_prefix_start_byte < ?)
  )`, want: []string{"(account_scope=? AND request_id=?"}},
		{name: "attempt output overlap mark", class: "hot", src: "settlement_output.go",
			sql: `
UPDATE settlement_attempt_outputs
SET overlapping_or_duplicate = 1
WHERE account_scope = ?
  AND request_id = ?
  AND output_available = 1
  AND NOT (attempt_n = ? AND provider_id = ?)
  AND (
      NOT (output_prefix_end_byte <= ? OR output_prefix_start_byte >= ?)
      OR output_hash = ?
      OR (attempt_n < ? AND output_prefix_start_byte > ?)
      OR (attempt_n > ? AND output_prefix_start_byte < ?)
  )`, want: []string{"(account_scope=? AND request_id=?"}},

		// --- periodic: settlement run (settlement.go) ---
		// TODO(#355 follow-up: unsettled-credit partial index): the two
		// RunSettlement quarantine UPDATEs search idx_lrc_quarantine by
		// (quarantined = 0, ts_utc < window end), which matches every
		// historical credit that was never quarantined, settled or not, inside
		// the settlement's write transaction. The bounded plan needs a partial
		// index WHERE settled = 0 on ledger_request_credits; its first build
		// reads the whole table, so it ships with a paced, operator-run build
		// (like migrate-indexes), not in this PR.
		{name: "settlement conflicting id quarantine", class: "periodic", src: "settlement.go",
			srcText: "`\nUPDATE ledger_request_credits\n   SET quarantined = 1,\n       quarantine_reason = COALESCE(quarantine_reason, 'conflicting_settlement_id'),\n       updated_at_utc = ?\n WHERE `+sqliteTimeBefore(\"ts_utc\")+`\n   AND settled = 0\n   AND settlement_id IS NOT NULL\n   AND quarantined = 0`"},
		{name: "settlement operator split quarantine", class: "periodic", src: "settlement.go",
			srcText: "`\nUPDATE ledger_request_credits\n   SET quarantined = 1,\n       quarantine_reason = COALESCE(quarantine_reason, 'operator_split_mismatch'),\n       updated_at_utc = ?\n WHERE `+sqliteTimeBefore(\"ts_utc\")+`\n   AND settled = 0\n   AND settlement_id IS NULL\n   AND quarantined = 0\n   AND (\n       (\n           SELECT COUNT(*)\n             FROM ledger_operator_credits\n            WHERE request_credit_id = ledger_request_credits.id\n       ) != 1\n       OR (\n           SELECT COALESCE(SUM(operator_credits), 0)\n             FROM ledger_operator_credits\n            WHERE request_credit_id = ledger_request_credits.id\n       ) + provider_credits != gross_credits\n   )`"},
		{name: "settlement missed window probe", class: "periodic", src: "settlement.go",
			sql: `SELECT (SELECT MIN(ts_utc) FROM ledger_request_credits WHERE ts_utc < ?), (SELECT MIN(window_end_utc) FROM ledger_settlement_windows WHERE cadence_days = ?)`},
		// --- periodic: prepaid hold charging (prepaid.go) ---
		{name: "prepaid orphaned hold close", class: "periodic", src: "prepaid.go",
			sql: `
UPDATE prepaid_holds SET status = 'closed', closed_at_utc = ?
 WHERE status = 'active' AND status <> 'charged' AND (created_at_utc < ? OR (process_epoch <> ?
   AND NOT EXISTS (SELECT 1 FROM allowance_process_leases l WHERE l.process_epoch = prepaid_holds.process_epoch AND l.heartbeat_at_utc >= ?)))`},
		{name: "prepaid closed holds", class: "periodic", src: "prepaid.go",
			sql: `SELECT account_id, request_id, closed_at_utc FROM prepaid_holds WHERE status = 'closed' AND status <> 'charged'`},
		// --- periodic: reapers and prunes ---
		{name: "stale routed holds count", class: "periodic", sql: countStaleRoutedHoldsSQL, want: []string{"idx_routed_holds_active_created"}},
		{name: "stale routed holds list", class: "periodic", sql: listStaleRoutedHoldsSQL, want: []string{"idx_routed_holds_active_created"}},
		{name: "stale unlimited routed holds list", class: "periodic", sql: listStaleUnlimitedRoutedHoldsSQL, want: []string{"idx_routed_holds_active_created"}},
		{name: "allowance reservation reap", class: "periodic", src: "allowance_spend.go",
			sql:  `SELECT r.account_id, r.request_id FROM allowance_reservations r INDEXED BY idx_allowance_reservations_status LEFT JOIN allowance_process_leases l ON l.process_epoch = r.process_epoch WHERE r.status = 'active' AND r.process_epoch <> ? AND (l.process_epoch IS NULL OR l.heartbeat_at_utc < ?) LIMIT 500`,
			want: []string{"idx_allowance_reservations_status"}},
		{name: "allowance day totals prune", class: "periodic", src: "allowance_day_totals.go",
			sql:  `DELETE FROM allowance_day_totals WHERE (account_id, day) IN ( SELECT account_id, day FROM allowance_day_totals WHERE day < ? LIMIT ?)`,
			want: []string{"idx_allowance_day_totals_day"}},
		{name: "unlimited paced refusals prune", class: "periodic", src: "unlimited_plan.go",
			sql:  `DELETE FROM unlimited_paced_hourly WHERE rowid IN (SELECT rowid FROM unlimited_paced_hourly WHERE hour_bucket_ms < ? LIMIT ?)`,
			want: []string{"idx_unlimited_paced_hourly_bucket"}},
		{name: "prk retention walk", class: "periodic", src: "routed_retention.go",
			sql:  `SELECT rowid, created_unix_ns FROM prepaid_request_keys WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`,
			want: []string{"INTEGER PRIMARY KEY"}},
		{name: "prk retention delete", class: "periodic", src: "routed_retention.go",
			srcText: "`DELETE FROM prepaid_request_keys AS prk WHERE prk.rowid = ?2 AND `+prkRetentionEligibleSQL"},
		{name: "wholesale fold scan", class: "periodic", sql: wholesaleFoldScanChunkSQL, want: []string{"idx_request_log_ts_utc"}},
		{name: "wholesale fold young check", class: "periodic", sql: wholesaleFoldYoungCheckSQL},
		{name: "wholesale fold delete", class: "periodic", sql: wholesaleFoldDeleteGroupSQL},
		// --- periodic: output journal (settlement_output.go) ---
		{name: "output journal pending", class: "periodic", src: "settlement_output.go",
			sql: `SELECT account_scope, request_id, attempt_n, provider_id FROM settlement_attempt_output_journal INDEXED BY idx_saoj_pending WHERE materialized_at_utc IS NULL AND poisoned_at_utc IS NULL ORDER BY id LIMIT ?`},
		{name: "output journal pending count", class: "periodic", src: "settlement_output.go",
			sql: `SELECT COUNT(*) FROM settlement_attempt_output_journal WHERE materialized_at_utc IS NULL AND poisoned_at_utc IS NULL`},
		{name: "output journal open poison count", class: "periodic", src: "settlement_output.go",
			sql: `SELECT COUNT(*) FROM settlement_attempt_output_journal WHERE poisoned_at_utc IS NOT NULL AND poison_acknowledged_at_utc IS NULL`},
		{name: "output journal prune", class: "periodic", src: "settlement_output.go",
			sql:  `DELETE FROM settlement_attempt_output_journal WHERE id IN ( SELECT id FROM settlement_attempt_output_journal INDEXED BY idx_saoj_materialized_retention WHERE materialized_at_utc IS NOT NULL AND poisoned_at_utc IS NULL AND materialized_at_utc < ? ORDER BY materialized_at_utc, id LIMIT ? )`,
			want: []string{"USING INDEX idx_saoj_materialized_retention (materialized_at_utc>? AND materialized_at_utc<?)"}},
		{name: "route journal prune walk", class: "periodic", db: "journal", src: "route_snapshot_journal_prune.go",
			sql: `
SELECT id, account_scope, request_id, attempt_n, provider_id,
       route_snapshot_digest, route_snapshot_json, created_at_utc, mirrored_at_utc,
       compute_integrity_capture_required, compute_integrity_sampling_profile_covered,
       compute_integrity_hardware_runtime_class_digest, relay_blind_provider_binding_digest,
       served_model_dispatch
  FROM settlement_route_snapshot_journal
 WHERE id > ?
 ORDER BY id
 LIMIT ?`, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "route journal prune delete", class: "periodic", db: "journal", src: "route_snapshot_journal_prune.go",
			sql: `
DELETE FROM settlement_route_snapshot_journal
 WHERE id = ? AND route_snapshot_digest = ? AND mirrored_at_utc IS NOT NULL`, want: []string{"INTEGER PRIMARY KEY"}},
		// --- periodic: evidence retention and ledger rollup ---
		{name: "retention candidates", class: "periodic", src: "evidence_retention.go",
			sql:  `SELECT lrc.id, lrc.request_id, lrc.ts_utc, EXISTS (SELECT 1 FROM settlement_evidence_archived_credits a WHERE a.request_credit_id = lrc.id), COALESCE(h.credit_id <= ?, 0), COALESCE(h.reason, '') FROM ledger_request_credits lrc LEFT JOIN settlement_evidence_retention_holds h ON h.request_id = lrc.request_id WHERE lrc.id > ? ORDER BY lrc.id LIMIT ?`,
			want: []string{"INTEGER PRIMARY KEY"}},
		{name: "retention holds window", class: "periodic", src: "evidence_retention.go",
			sql:  `SELECT request_id, credit_id, reason FROM settlement_evidence_retention_holds WHERE credit_id > ? AND credit_id <= ? ORDER BY credit_id LIMIT ?`,
			want: []string{"idx_serh_credit"}},
		{name: "retention evidence credits", class: "periodic", src: "evidence_retention.go",
			sql: `SELECT * FROM ledger_request_credits WHERE request_id = ? ORDER BY id`, want: []string{"(request_id=?)"}},
		// TODO(#355 follow-up: ledger rollup request index): reader-only, but
		// each page walks the provider's credits before the payout window by
		// (provider_id, ts_utc) and filters settlement_id; an index led by
		// (provider_id, settlement_id, request_id) would bound it to the payout.
		{name: "ledger rollup request walk", class: "periodic", src: "ledger_rollup.go",
			sql:  `SELECT DISTINCT request_id FROM ledger_request_credits WHERE provider_id = ? AND ts_utc < ? AND settlement_id = ? AND request_id > ? ORDER BY request_id LIMIT ?`,
			want: []string{"(provider_id=?"}},
		{name: "routed charge rollup walk", class: "periodic", src: "routed_charge_rollup.go",
			sql:  `SELECT charge_id, substr(charged_at, 1, 13), substr(charged_at, 1, 10), account_id, COALESCE(NULLIF(normalized_model, ''), model), funding, unlimited_applied, prompt_tokens, cached_prompt_tokens, completion_tokens, gross_credits FROM routed_billing_charges WHERE charge_id > ? AND charge_id <= ? ORDER BY charge_id LIMIT ?`,
			want: []string{"INTEGER PRIMARY KEY"}},
		{name: "ledger rollup operator credits delete", class: "periodic", src: "ledger_rollup.go",
			srcText: "`DELETE FROM ledger_operator_credits WHERE request_credit_id IN (` + ph + `)`",
			sql:     `DELETE FROM ledger_operator_credits WHERE request_credit_id IN (?, ?)`, want: []string{"(request_credit_id=?)"}},
		{name: "ledger rollup request credits delete", class: "periodic", src: "ledger_rollup.go",
			srcText: "`DELETE FROM ledger_request_credits WHERE id IN (` + ph + `)`",
			sql:     `DELETE FROM ledger_request_credits WHERE id IN (?, ?)`, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "ledger rollup archived credits delete", class: "periodic", src: "ledger_rollup.go",
			srcText: "`DELETE FROM settlement_evidence_archived_credits WHERE request_credit_id IN (` + ph + `)`",
			sql:     `DELETE FROM settlement_evidence_archived_credits WHERE request_credit_id IN (?, ?)`, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "ledger rollup identity snapshots delete", class: "periodic", src: "ledger_rollup.go",
			sql: `DELETE FROM ledger_provider_identity_snapshots WHERE request_id = ?`, want: []string{"(request_id=?)"}},
		{name: "ledger rollup holds delete", class: "periodic", src: "ledger_rollup.go",
			sql: `DELETE FROM ledger_rollup_holds WHERE request_id = ?`},
		{name: "retention hold delete", class: "periodic", src: "evidence_retention.go",
			sql: `DELETE FROM settlement_evidence_retention_holds WHERE request_id = ?`},
		{name: "receipt audit outbox prune", class: "periodic", src: "settlement_receipts.go",
			sql: `
DELETE FROM settlement_receipt_audit_outbox
 WHERE id IN (
       SELECT id
         FROM settlement_receipt_audit_outbox INDEXED BY idx_srao_drained_retention
        WHERE drained_at_utc IS NOT NULL
          AND poisoned_at_utc IS NULL
          AND julianday(drained_at_utc) < julianday(?)
     ORDER BY julianday(drained_at_utc), id
        LIMIT ?
 )`,
			want: []string{"idx_srao_drained_retention"}},
		{name: "routed charge hourly rollup prune", class: "periodic", src: "routed_charge_rollup.go",
			sql: `
DELETE FROM routed_charge_hourly_rollup
 WHERE (hour_utc, account_id, model, funding, unlimited_applied) IN (
     SELECT hour_utc, account_id, model, funding, unlimited_applied
       FROM routed_charge_hourly_rollup
      WHERE hour_utc < ?
      ORDER BY hour_utc
      LIMIT ?
 )`, want: []string{"(hour_utc<?)"}},
		{name: "earnings rollup bucket delete", class: "periodic", src: "earnings_rollup.go",
			sql: `DELETE FROM provider_earnings_rollup WHERE provider_id = ? AND bucket_hour = ?`, want: []string{"(provider_id=? AND bucket_hour=?)"}},
		{name: "key spend alerts prune", class: "periodic", src: "key_budget.go",
			sql: `
DELETE FROM prepaid_key_spend_alerts
 WHERE status IN ('delivered', 'failed') AND updated_at_utc < ?`,
			// One row per key, budget period and threshold crossed, deleted
			// once delivered or failed and past retention: bounded by keys,
			// not by request traffic.
			allowScan: []string{"prepaid_key_spend_alerts"}},
		{name: "allowance lease prune", class: "periodic", src: "allowance_spend.go",
			sql: `DELETE FROM allowance_process_leases WHERE heartbeat_at_utc < ? AND process_epoch <> ?`},
		{name: "unlimited trial pace clear", class: "hot", src: "unlimited_plan.go",
			sql: `DELETE FROM unlimited_pace WHERE account_id = ? AND updated_ms < ?`},
		// --- periodic: pool-proven rollup and pool sweeps ---
		{name: "pool proven capture", src: "code", class: "periodic", sql: poolProvenCaptureSQL(), want: []string{"INTEGER PRIMARY KEY"}},
		{name: "pool proven evaluate", src: "code", class: "periodic", sql: poolProvenEvaluateSQL()},
		{name: "pool proven attempts query", class: "periodic", src: "pool_proven.go",
			sql: `SELECT provider_id, pool_id, pool_model_id, manifest_version, manifest_core_digest, artifact_hash_algorithm, artifact_hash, runtime_source, pool_member_account_id, pool_operator_account_id FROM pool_proven_rollup_attempts WHERE counted = 1 AND pool_id <> '' AND julianday(finality_at_utc) BETWEEN julianday(?) AND julianday(?) ORDER BY route_snapshot_id LIMIT ?`,
			// TODO(#355 follow-up: pool-proven finality index): this read runs on
			// the read-only handle (no write lock) but walks the whole rollup
			// table. The fix is an expression index on julianday(finality_at_utc)
			// WHERE counted = 1, whose first build on a large table would hold the
			// writer at startup, so it ships separately with a paced build.
			allowScan: []string{"pool_proven_rollup_attempts"}},
		{name: "relay-blind unrecorded sweep", src: "code", class: "periodic", sql: unrecordedRelayBlindSweepSQL},
	}
}

// openPlanInventoryDBs opens coordinator.db through the production migration
// path (requestlog.OpenStore, `coordinator migrate-indexes`, billing.NewStore)
// and the route-snapshot journal database. The request_log reconciliation
// indexes come from migrate-indexes, which every deploy runs (see
// requestlog.migrationKeyDefs); the prepaid admission and allowance close
// lookups by (account_id, external_request_id) depend on them.
func openPlanInventoryDBs(t *testing.T) map[string]*sql.DB {
	t.Helper()
	ctx := context.Background()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	if err := reqStore.MigrateIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	journalDB, err := sql.Open("sqlite", sqliteutil.WithManualWALCheckpointPragmas(filepath.Join(t.TempDir(), "coordinator.db.route-snapshots")))
	if err != nil {
		t.Fatal(err)
	}
	journalDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = journalDB.Close() })
	store.SetRouteSnapshotJournalDB(journalDB)
	if err := store.InitRouteSnapshotJournal(ctx); err != nil {
		t.Fatal(err)
	}
	if err := EnsureGenesisCreditCacheTriggers(ctx, store.db); err != nil {
		t.Fatal(err)
	}
	return map[string]*sql.DB{"": store.db, "journal": journalDB}
}

func TestQueryPlanInventoryCoordinator(t *testing.T) {
	cases := planResolve(t, planInventoryCoordinator())
	assertPlanSources(t, cases)
	dbs := openPlanInventoryDBs(t)
	for name, db := range dbs {
		if n := scalar(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_stat1'`); n != 0 {
			t.Fatalf("%q: fixture must start without sqlite_stat1 (production has none)", name)
		}
	}
	runPlanInventory(t, "no-stats", dbs, cases)
	for _, db := range dbs {
		planFillAndAnalyze(t, db, 1000, planFinishedRows)
	}
	runPlanInventory(t, "analyzed", dbs, cases)
}

// planCoordinatorDeleteAllow lists DELETE targets of this package with no
// inventory entry, each with why its plan cannot grow with traffic.
// planSrcValues gives the SQL of the Go values joined into srcText
// statements (planResolve).
var planSrcValues = map[string]string{
	"accountFrozenSQL":           accountFrozenSQL,
	"prepaidRequestRowsSQL":      prepaidRequestRowsSQL,
	`sqliteTimeBefore("ts_utc")`: sqliteTimeBefore("ts_utc"),
	"prkRetentionEligibleSQL":    prkRetentionEligibleSQL,
	"ph":                         "?, ?",
}

var planCoordinatorDeleteAllow = map[string]string{
	"genesis_paid_credits_ph_changes":     "trigger body; trims by seq, the INTEGER PRIMARY KEY",
	"allowance_day_totals_meta":           "single version row",
	"prepaid_ledger_totals_meta":          "single version row",
	"routed_charge_rollup_meta":           "single version row",
	"prepaid_ledger_totals":               "one row per account; cleared only by the one-time rebuild",
	"card_funded_account_holds":           "trigger body keyed by account_id (one row per held account)",
	"card_funded_request_credits":         "trigger body keyed by request_credit_id (primary key)",
	"partner_application_terms":           "account closure by application id (admin)",
	"prepaid_base_hd_rejected_txs":        "one (account_id, tx_hash) primary-key row",
	"routed_charge_promo_pending":         "trigger body and drain keyed by promo_id (primary key)",
	"seller_worker_leases":                "one lease row per treasury",
	"settlement_eligible_request_credits": "TEMP table of the running settlement",
	"wholesale_statement_line_items":      "one statement's lines by wholesale_statement_id (admin)",
}

func TestQueryPlanInventoryCoordinatorDeleteTargets(t *testing.T) {
	assertDeleteTargetsCovered(t, planResolve(t, planInventoryCoordinator()), planCoordinatorDeleteAllow)
}

// TestQueryPlanInventoryCoordinatorWriteLiterals plans every complete
// UPDATE/DELETE literal of the billing and request_log packages (both write
// coordinator.db) and of the route-snapshot journal.
func TestQueryPlanInventoryCoordinatorWriteLiterals(t *testing.T) {
	dbs := openPlanInventoryDBs(t)
	assertWriteLiteralsPlanned(t, []string{".", "../requestlog"}, []*sql.DB{dbs[""], dbs["journal"]}, planCoordinatorWriteAllow)
}

// planCoordinatorWriteAllow lists write literals that may scan, keyed by
// file and the first 100 characters of the normalised statement.
var planCoordinatorWriteAllow = map[string]string{
	// One-time or version-gated startup migrations.
	"store.go: UPDATE ledger_request_credits SET charged_prompt_tokens = prompt_tokens WHERE charged_prompt_tokens ":                  "one-time backfill (runBillingMaintenanceOnce)",
	"store.go: UPDATE ledger_request_credits SET provider_reported_prompt_tokens = prompt_tokens WHERE provider_rep":                  "one-time backfill (runBillingMaintenanceOnce)",
	"unlimited_subscription.go: UPDATE unlimited_subscription_invoices SET invoice_kind = CASE WHEN EXISTS(SELECT 1 FROM plan_fee_ch": "backfill in the same transaction that adds the column",
	"earnings_rollup.go: UPDATE provider_earnings_rollup_buckets SET ageing_credits = 0, held_credits = 0, ageing_earliest_ut":        "runs only when the rollup definition changes",
	"prepaid_stripe.go: UPDATE prepaid_stripe_auto_recharge SET tracked_failures = consecutive_failures WHERE tracked_failur":         "startup adoption; one row per account with auto-recharge",
	// Single-row or bounded tables.
	"evidence_retention.go: UPDATE settlement_evidence_retention_state SET lap_overdue_requests = 0 WHERE lap_eligible_requests ": "single state row",
	"key_budget.go: DELETE FROM prepaid_key_spend_alerts WHERE status IN ('delivered', 'failed') AND updated_at_utc < ?":          "rows per key and threshold crossed, pruned; see the inventory entry",
	"card_topup_limits.go: UPDATE card_topup_reservations SET status = 'released', updated_at_utc = ? WHERE checkout_session_id":  "walks idx_card_topup_reservations_open, which holds open reservations only",
	"affiliate.go: UPDATE affiliate_ledger SET status = 'void', settlement_ref = 'blocked_attribution' WHERE status = '":          "walks idx_al_pending_mature, which holds pending entries only",
	// Admin or rare operator paths.
	"account_closure.go: DELETE FROM partner_application_terms WHERE application_id IN (SELECT id FROM partner_applications W": "account closure (admin); partner applications are few",
	// TODO(#355 follow-up: payout void index): voiding a payout reverts its
	// credits by settlement_id, which has no index on ledger_request_credits.
	// Operator-only and rare; the index needs a paced build.
	"payout.go: UPDATE ledger_request_credits SET settled = 0, settlement_id = NULL, updated_at_utc = ? WHERE settle": "operator payout void; follow-up index",
	// TODO(#355 follow-up: Stripe webhook lookups): these run once per Stripe
	// event. Their columns only have partial indexes (WHERE col <> ''), which
	// SQLite cannot use for "col = ?"; adding "AND col <> ''" to each query
	// (or a plain index) bounds them. Tables grow with paid conversions, not
	// with request traffic.
	"promo_codes.go: UPDATE promo_redemptions SET status = 'released', updated_at_utc = ? WHERE checkout_session_id = ? A":           "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET card_fingerprint = ?, updated_at_utc = ? WHERE source_ref = ? AND rail ":     "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET checkout_session_id = ?, updated_at_utc = ? WHERE source_ref = ? AND ra":     "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET status = 'clawed_back', updated_at_utc = ? WHERE source_ref = ? AND rai":     "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET status = 'redeemed', bonus_credits = ?, updated_at_utc = ? WHERE source":     "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET status = 'redeemed', updated_at_utc = ? WHERE source_ref = ? AND rail =":     "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET status = 'reserved', updated_at_utc = ? WHERE source_ref = ? AND rail =":     "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET status = 'superseded_by_referral', updated_at_utc = ? WHERE source_ref ":     "Stripe webhook; follow-up",
	"promo_stripe_payg.go: UPDATE promo_redemptions SET status = 'voided', updated_at_utc = ? WHERE source_ref = ? AND rail = '":     "Stripe webhook; follow-up",
	"pass_plan.go: UPDATE pass_card_fingerprints SET state = 'released', radar_active_listed = 0, updated_at_utc = ? WH":             "Stripe webhook; follow-up",
	"unlimited_trial_cards.go: UPDATE unlimited_trial_fingerprints SET radar_list_id=?, radar_refused_list_id='', radar_refused_ms=": "Stripe Radar sync; follow-up",
	"unlimited_trial_cards.go: UPDATE unlimited_trial_fingerprints SET radar_refused_list_id=?, radar_refused_ms=? WHERE card_finge": "Stripe Radar sync; follow-up",
}
