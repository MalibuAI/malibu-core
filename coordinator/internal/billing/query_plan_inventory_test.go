package billing

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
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
	"subscription_ban_signals":             "cards and sign-in hashes of active bans only",
	"plan_lock_signals":                    "cards and sign-in hashes of active non-renewals only",
	"ledger_settlement_windows":            "one row per settlement cadence window (weekly)",
	"allowance_process_leases":             "one row per coordinator process epoch",
	"ledger_settlement_quarantine_recheck": "credits below the settlement quarantine watermark written since the last settlement run; each run empties it",
}

var planBoundedIndexes = map[string]string{
	"idx_prepaid_holds_open":          "WHERE status <> 'charged': prepaid holds not yet charged (in flight)",
	"idx_routed_holds_active_created": "WHERE status = 'active': open routed holds only",
	"idx_plan_renewal_locks_active":   "WHERE released_at_utc = '': active plan locks only",
	"idx_subscription_bans_active":    "WHERE released_at_utc = '': active bans only",
	"idx_acl_owed":                    "WHERE owed_credits > 0: commission debts not collected yet",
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
		{name: "reseller account check", class: "hot", src: "reseller.go",
			sql:  `SELECT EXISTS(SELECT 1 FROM reseller_accounts WHERE account_id = ?)`,
			want: []string{"(account_id=?)"}},
		{name: "reseller account has child key", class: "hot", src: "reseller.go",
			sql:  `SELECT EXISTS(SELECT 1 FROM prepaid_key_budgets WHERE account_id = ? AND is_reseller_child = 1)`,
			want: []string{"(account_id=?)"}},
		{name: "reseller crypto-only routed holds", class: "hot", src: "reseller.go",
			sql:  `SELECT COALESCE(SUM(bound_credits), 0) FROM routed_holds WHERE account_id = ? AND funding = 'prepaid' AND status = 'active' AND crypto_only = 1`,
			want: []string{"(account_id=? AND status=? AND funding=?)"}},
		{name: "reseller topup idempotency lookup", class: "hot", src: "key_budget.go",
			sql:  `SELECT delta_credits FROM reseller_key_topup_idempotency WHERE account_id = ? AND key_id = ? AND idempotency_key = ?`,
			want: []string{"(account_id=? AND key_id=? AND idempotency_key=?)"}},
		{name: "request has open hold", class: "hot", src: "key_budget.go",
			sql: `SELECT EXISTS(SELECT 1 FROM prepaid_holds WHERE account_id = ?1 AND request_id = ?2 AND status <> 'charged') OR EXISTS(SELECT 1 FROM promo_credit_holds WHERE account_id = ?1 AND request_id = ?2 AND source_type = 'fleet' AND status <> 'charged') OR EXISTS(SELECT 1 FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid' AND rc.hold_id IS NULL) OR EXISTS(SELECT 1 FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid' AND mc.hold_id IS NULL)`},
		// --- hot path: routed holds, Unlimited and Pass admission ---
		{name: "unlimited admit open holds", class: "hot", src: "unlimited_plan.go",
			sql:  `SELECT max_prompt_tokens, max_output_tokens, unlimited_provisional_units FROM routed_holds WHERE account_id = ? AND unlimited_applied = 1 AND status = 'active' AND offline = 0`,
			want: []string{"(account_id=? AND status=?)"}},
		{name: "pass admit open holds", class: "hot", src: "pass_plan.go",
			sql:  `SELECT max_prompt_tokens, max_output_tokens FROM routed_holds WHERE account_id = ? AND status = 'active' AND pass_applied = 1 AND offline = 0 LIMIT ?`,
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

		{name: "tron deposit watch", class: "periodic", src: "prepaid_tron.go",
			sql: `SELECT a.account_id, a.derivation_index, a.tron_address, a.tron_hex_address, a.created_at_utc, viewed_at_utc, checked_at_utc
  FROM (
        SELECT account_id, checked_at_utc, viewed_at_utc
          FROM prepaid_tron_watch
         WHERE viewed_at_utc >= ? AND viewed_at_utc < ? AND checked_at_utc < ?
         ORDER BY checked_at_utc ASC, viewed_at_utc DESC
         LIMIT ?
       )
  JOIN prepaid_tron_deposit_addresses a USING (account_id)
 ORDER BY checked_at_utc ASC, viewed_at_utc DESC`, want: []string{"idx_prepaid_tron_watch_recent"}},
		{name: "recovery mutable ledger row probe", class: "periodic", src: "recovery.go",
			srcText: "`\nSELECT EXISTS(\n    SELECT 1\n      FROM ledger_request_credits\n     WHERE +quarantined = 0\n       AND settled = 0\n       AND settlement_id IS NULL\n       AND `+requestAttemptMatchPredicateSQL+`\n)`"},
		// The recovery orphan scan reads and quarantines one batch of credit
		// ids. It must stay on the primary key: idx_lrc_quarantine's
		// quarantined = 0 prefix walks every never-quarantined credit.
		{name: "recovery orphan candidates", class: "periodic", src: "code",
			sql:  `SELECT id FROM ledger_request_credits` + orphanCandidatePredicateSQL(planPlaceholders(recoverLedgerBatchRows)),
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "recovery orphan quarantine", class: "periodic", src: "code",
			sql: `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, 'missing_request_log'),
       updated_at_utc = ?` + orphanCandidatePredicateSQL(planPlaceholders(recoverLedgerBatchRows)),
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid=?)"}},
		// The recovery request phase (recovery_phase=request) runs these
		// per request_log row in the write transaction for dirty rows; the
		// read-only prefilter runs the batched forms below once per batch.
		{name: "recovery request rows", class: "periodic", src: "recovery.go",
			srcText:   "`\nSELECT rl.id, rl.ts_utc, rl.request_id, rl.account_id, rl.model, rl.provider_assigned_id,\n       rl.prompt_tokens, rl.cached_prompt_tokens, rl.completion_tokens, rl.estimated_completion_tokens,\n       rl.status, rl.stream, rl.error_code, rl.cache_quarantine_reason,\n       rl.retried, rl.requested_privacy_mode, rl.effective_privacy_outcome,\n       rl.positive_verification_excluded, rl.rewards_excluded,\n       -- SPEC-002 v1.5.2 / SPEC-005 v0.3.3 (issue #168): prefer\n       -- persisted rl.attempt_n when non-NULL; fall back to the\n       -- v0.3.1 id-ASC derivation for legacy NULL rows during the\n       -- rollout window. Both paths compute identical ordinals.\n       `+requestLogAttemptOrdinalSQL(\"rl\")+` AS attempt_n\n  FROM request_log rl\n\t WHERE rl.id IN (`+clause+`)\n\t   AND rl.provider_assigned_id IS NOT NULL\n\t   AND rl.status != 503\n\t ORDER BY rl.ts_utc, rl.id`",
			srcValues: map[string]string{"requestLogAttemptOrdinalSQL(\"rl\")": requestLogAttemptOrdinalSQL("rl"), "clause": planPlaceholders(recoverLedgerBatchRows)},
			want:      []string{"SEARCH rl USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "recovery provider identity", class: "periodic", src: "recovery.go",
			sql: `
	SELECT provider_id, config_snapshot_id, provider_reported_prompt_tokens, runtime_source FROM ledger_provider_identity_snapshots
	 WHERE request_id = ? AND attempt_n = ? AND provider_assigned_id = ?
		 ORDER BY id DESC LIMIT 1`,
			want: []string{"(request_id=? AND attempt_n=? AND provider_assigned_id=?)"}},
		{name: "recovery config snapshot by id", class: "periodic", src: "snapshot.go",
			sql: `
SELECT provider_share_bps, global_multiplier_ppm, rate_card_json
  FROM ledger_config_snapshots
 WHERE id = ?`,
			want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "recovery config snapshot at", class: "periodic", src: "snapshot.go",
			sql: `
SELECT id, provider_share_bps, global_multiplier_ppm, rate_card_json
  FROM ledger_config_snapshots
 WHERE effective_at_utc <= ?
 ORDER BY effective_at_utc DESC, id DESC
 LIMIT 1`,
			want: []string{"idx_lcs_effective_at (effective_at_utc<?)"}},
		{name: "recovery pool manifest route", class: "periodic", src: "settlement_receipts.go",
			sql: `
SELECT provider_session_id, provider_generation_id, paid_entrypoint,
       provider_receipt_key_id, provider_receipt_key_source, model_id,
       provider_reported_model_hash, expected_catalog_model_hash, catalog_id,
       catalog_body_digest, catalog_signature_key_id,
       catalog_signature_pubkey_fingerprint, catalog_expires_at_unix_ms,
       spec008_hash_status, route_snapshot_policy_version, route_snapshot_mode,
       route_decision_ts_unix_ms, request_start_ts_unix_ms,
       pending_deadline_seconds, prompt_hash_basis, prompt_hash,
       compute_integrity_capture_required, compute_integrity_sampling_profile_covered,
       compute_integrity_hardware_runtime_class_digest,
       route_snapshot_digest, route_snapshot_json
FROM settlement_route_snapshots
WHERE account_scope = ? AND request_id = ? AND attempt_n = ? AND provider_id = ?`,
			want: []string{"(account_scope=? AND request_id=? AND attempt_n=? AND provider_id=?)"}},
		{name: "recovery settlement policy", class: "periodic", src: "recovery.go",
			sql: `
SELECT account_scope, route_snapshot_mode, route_snapshot_policy_version
  FROM settlement_route_snapshots
 WHERE account_scope = ?
   AND request_id = ? AND attempt_n = ? AND provider_id = ?
 ORDER BY id DESC
 LIMIT 1`,
			want: []string{"(account_scope=? AND request_id=? AND attempt_n=? AND provider_id=?)"}},
		{name: "recovery existing credit", class: "periodic", src: "recovery.go",
			sql: `
SELECT id, gross_credits, provider_credits, usage_source, cached_prompt_tokens, estimated_completion_tokens,
       prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
       provider_share_bps, fault_flag, quarantined, settled, settlement_id,
       COALESCE(settlement_policy_mode, 'legacy'),
       COALESCE(member_pricing_applied, 0),
       prompt_cache_hit_rate_per_mtok,
       COALESCE(prefill_multiplier_ppm, 1000000)
  FROM ledger_request_credits
 WHERE request_id = ? AND attempt_n = ? AND provider_id = ?
 LIMIT 1`,
			want: []string{"(request_id=? AND attempt_n=? AND provider_id=?)"}},
		{name: "recovery existing credit operator rows", class: "periodic", src: "recovery.go",
			sql:  `SELECT COALESCE(SUM(operator_credits), 0), COUNT(*) FROM ledger_operator_credits WHERE request_credit_id = ?`,
			want: []string{"(request_credit_id=?)"}},
		{name: "recovery existing credit verified receipt", class: "periodic", src: "recovery.go",
			srcText:   "`\nSELECT sao.usage_canonical_json\n  FROM ledger_request_credits lrc\n  JOIN settlement_receipt_verdicts srv\n    ON srv.account_scope_hash = lrc.settlement_account_scope_hash\n   AND srv.request_id = lrc.request_id\n   AND srv.attempt_n = lrc.attempt_n\n   AND srv.provider_id = lrc.provider_id\n   AND srv.route_snapshot_mode = 'enforce'\n   AND srv.route_snapshot_policy_version = lrc.settlement_policy_version\n   AND srv.closed = 1\n  JOIN settlement_route_snapshots srs\n    ON srs.request_id = lrc.request_id\n   AND srs.attempt_n = lrc.attempt_n\n   AND srs.provider_id = lrc.provider_id\n   AND srs.route_snapshot_digest = srv.route_snapshot_digest\n   AND srs.route_snapshot_mode = 'enforce'\n   AND srs.route_snapshot_policy_version = lrc.settlement_policy_version\n  JOIN settlement_attempt_outputs sao\n    ON sao.account_scope = srs.account_scope\n   AND sao.request_id = srs.request_id\n   AND sao.attempt_n = srs.attempt_n\n   AND sao.provider_id = srs.provider_id\n   AND sao.overlapping_or_duplicate = 0\n WHERE lrc.id = ?\n   AND `+payableSettlementOutcomeSQL(\"srv\", \"srs\")+`\n   AND lrc.settlement_policy_mode = 'enforce'\n   AND lrc.settlement_account_scope_hash IS NOT NULL\n   AND lrc.settlement_policy_version IS NOT NULL\n LIMIT 1`",
			srcValues: map[string]string{"payableSettlementOutcomeSQL(\"srv\", \"srs\")": payableSettlementOutcomeSQL("srv", "srs")},
			want:      []string{"SEARCH lrc USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "recovery existing credit evidence archived", class: "periodic", src: "recovery.go",
			sql:  `SELECT (SELECT COUNT(*) FROM settlement_evidence_archived_credits WHERE request_credit_id = ?) + (SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id = ?)`,
			want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		// The read-only prefilter's batched forms of the reads above, one
		// statement per batch (recovery_prefilter_batch.go). The VALUES-keyed
		// reads may scan only their bound keys (the CTE k), never a table;
		// TestRecoveryPrefilterBatchSQLMatchesSingleRowReads ties each to the
		// single-row read it batches.
		{name: "recovery prefilter identities", class: "periodic", src: "code", sql: recoveryPrefilterIdentitySQL(recoveryValuesRows(recoverLedgerBatchRows, 3)),
			want: []string{"SEARCH lpis USING INDEX", "(request_id=? AND attempt_n=? AND provider_assigned_id=?)"}, allowScan: recoveryValuesScan},
		{name: "recovery prefilter route snapshots", class: "periodic", src: "code", sql: recoveryPrefilterRouteSQL(recoveryValuesRows(recoverLedgerBatchRows, 4)),
			want: []string{"SEARCH srs USING INDEX", "(account_scope=? AND request_id=? AND attempt_n=? AND provider_id=?)"}, allowScan: recoveryValuesScan},
		{name: "recovery prefilter credits", class: "periodic", src: "code", sql: recoveryPrefilterCreditSQL(recoveryValuesRows(recoverLedgerBatchRows, 3)),
			want: []string{"SEARCH lrc USING INDEX", "(request_id=? AND attempt_n=? AND provider_id=?)"}, allowScan: recoveryValuesScan},
		{name: "recovery prefilter operator rows", class: "periodic", src: "code", sql: recoveryPrefilterOperatorSQL(planPlaceholders(recoverLedgerBatchRows)),
			want: []string{"(request_credit_id=?)"}},
		{name: "recovery prefilter receipt usage", class: "periodic", src: "code", sql: recoveryPrefilterReceiptSQL(planPlaceholders(recoverLedgerBatchRows)),
			want: []string{"SEARCH lrc USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "recovery prefilter archive marks", class: "periodic", src: "code", sql: recoveryPrefilterArchivedSQL(planPlaceholders(recoverLedgerBatchRows)),
			want: []string{"settlement_evidence_archived_credits USING INTEGER PRIMARY KEY (rowid=?)", "settlement_evidence_archived_unpayable_credits USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "recovery prefilter snapshot at", class: "periodic", src: "code", sql: recoverySnapshotIDAtSQL,
			want: []string{"idx_lcs_effective_at (effective_at_utc<?)"}},
		// The orphan phase's floor: one min-seek per orphan batch, and a
		// bounded step past malformed ts_utc values.
		{name: "recovery orphan floor oldest request_log", class: "periodic", src: "code", sql: oldestRequestLogTSSQL,
			want: []string{"SEARCH request_log USING COVERING INDEX"}},
		{name: "recovery orphan floor next request_log", class: "periodic", src: "code", sql: oldestRequestLogTSAfterSQL,
			want: []string{"SEARCH request_log USING COVERING INDEX", "(ts_utc>?)"}},
		{name: "recovery ledger row exists", class: "periodic", src: "recovery.go",
			srcText: "`\nSELECT EXISTS(\n    SELECT 1\n      FROM ledger_request_credits\n     WHERE `+requestAttemptMatchPredicateSQL+`\n)`",
			want:    []string{"(request_id=? AND attempt_n=?)"}},

		// --- periodic: settlement run (settlement.go) ---
		// The two quarantine sweeps walk the rowid range above the
		// persisted checked-through watermark (#355 P1.5 follow-up), never idx_lrc_quarantine,
		// which holds every unquarantined credit before the window end.
		{name: "settlement quarantine watermark read", class: "periodic", sql: settlementQuarantineWatermarkReadSQL,
			want: []string{"ledger_settlement_quarantine_watermark USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "settlement conflicting id quarantine", class: "periodic", sql: settlementQuarantineConflictingSQL,
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid>?)"}},
		{name: "settlement operator split quarantine", class: "periodic", src: "code", sql: settlementQuarantineSplitSQL,
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid>?)"}},
		{name: "settlement quarantine watermark blocker", class: "periodic", sql: settlementQuarantineBlockerSQL,
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid>?)"}},
		{name: "settlement quarantine max credit", class: "periodic", sql: settlementQuarantineMaxCreditSQL},
		{name: "settlement quarantine blocker ts", class: "periodic", sql: settlementQuarantineBlockerTSSQL,
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "settlement quarantine recheck conflicting", class: "periodic", sql: settlementQuarantineRecheckConflictingSQL,
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "settlement quarantine recheck split", class: "periodic", src: "code", sql: settlementQuarantineRecheckSplitSQL,
			want: []string{"SEARCH ledger_request_credits USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "settlement quarantine recheck clear", class: "periodic", sql: settlementQuarantineRecheckClearSQL},
		{name: "settlement quarantine recheck queue by credit", class: "hot", src: "code", sql: queueSettlementQuarantineRecheckSQL + `lrc.id = ?`,
			want: []string{"SEARCH lrc USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "settlement quarantine recheck queue void releases", class: "periodic", src: "code", sql: queueSettlementQuarantineRecheckSQL + `lrc.id IN (SELECT request_credit_id FROM ledger_payout_void_releases WHERE payout_id = ?)`,
			want: []string{"SEARCH lrc USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "settlement quarantine watermark write", class: "periodic", sql: settlementQuarantineWatermarkWriteSQL},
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
		{name: "routed holds retention walk", class: "periodic", src: "routed_retention.go",
			sql:  `SELECT rowid, julianday(created_at) >= julianday(?) FROM routed_holds WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`,
			want: []string{"INTEGER PRIMARY KEY"}},
		{name: "routed holds retention max rowid", class: "periodic", src: "routed_retention.go",
			sql: `SELECT MAX(rowid) FROM routed_holds`},
		{name: "prk retention max rowid", class: "periodic", src: "routed_retention.go",
			sql: `SELECT MAX(rowid) FROM prepaid_request_keys`},
		// The re-check reads the charge through one of its UNIQUE ids
		// (hold_id or request_id) and the request's key row through its
		// primary key.
		{name: "routed holds retention delete", class: "periodic", src: "routed_retention.go",
			srcText: "`DELETE FROM routed_holds AS rh WHERE rh.rowid = ?2 AND `+routedHoldRetentionEligibleSQL+`\nRETURNING hold_id, member_discount_bps`",
			want:    []string{"INTEGER PRIMARY KEY (rowid=?)", "SEARCH rc USING INDEX sqlite_autoindex_routed_billing_charges_", "sqlite_autoindex_prepaid_request_keys_1 (account_id=? AND request_id=?)"}},
		{name: "routed holds retention keep discount", class: "periodic", sql: routedHoldRetentionKeepDiscountSQL,
			want: []string{"sqlite_autoindex_routed_billing_charges_1 (hold_id=?)"}},
		// --- hot path: routed admission guards that outlive a deleted hold ---
		{name: "routed charge by hold_id", class: "hot", sql: routedChargeOwnerByHoldIDSQL,
			want: []string{"sqlite_autoindex_routed_billing_charges_1 (hold_id=?)"}},
		{name: "routed charge by request_id", class: "hot", sql: routedChargeOwnerByRequestIDSQL,
			want: []string{"sqlite_autoindex_routed_billing_charges_2 (request_id=?)"}},
		{name: "media admit routed request_id taken", class: "hot", src: "media_billing.go",
			sql:  `SELECT EXISTS(SELECT 1 FROM routed_holds WHERE request_id = ?1) OR EXISTS(SELECT 1 FROM routed_billing_charges WHERE request_id = ?1)`,
			want: []string{"sqlite_autoindex_routed_holds_2 (request_id=?)", "sqlite_autoindex_routed_billing_charges_2 (request_id=?)"}},
		// The partner split's member-discount joins (partners_channel.go, an
		// admin aggregate assembled at run time, copied here): per charge, the
		// kept discount and the hold must be primary-key lookups. The
		// account_id predicate only bounds the outer table of this copy.
		{name: "partner split member discount joins", class: "periodic", src: "code",
			sql: `SELECT COALESCE(rbc.member_discount_bps, rcmd.member_discount_bps, rh.member_discount_bps, 0)
  FROM routed_billing_charges rbc
  LEFT JOIN routed_charge_member_discounts rcmd ON rcmd.hold_id = rbc.hold_id
  LEFT JOIN routed_holds rh ON rh.hold_id = rbc.hold_id
 WHERE rbc.account_id = ?`,
			want: []string{"idx_routed_charges_account", "sqlite_autoindex_routed_charge_member_discounts_1 (hold_id=?)", "sqlite_autoindex_routed_holds_1 (hold_id=?)"}},
		// Account closure's seller lookup (account_closure.go, assembled at run
		// time): through the hold and through the charge of a deleted hold.
		{name: "account closure routed sellers", class: "periodic", src: "code", sql: closureRoutedSellersSQL,
			want: []string{"idx_routed_charges_account", "sqlite_autoindex_routed_hold_sellers_1 (hold_id=?)"}},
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
		// --- periodic: non-renewal email poll (renewal_locks.go) ---
		{name: "plan non-renewal notices", src: "code", class: "periodic", sql: planNonRenewalNoticesSQL, want: []string{"l USING INDEX idx_plan_renewal_locks_active"}},
		{name: "insert matched plan locks", src: "code", class: "periodic", sql: insertMatchLocksSQL(banLockCandidatesSQL), allowScan: []string{"n"},
			want: []string{"b USING COVERING INDEX idx_subscription_bans_active", "k USING COVERING INDEX idx_plan_renewal_locks_operator (account_id=?)", "m USING INDEX sqlite_autoindex_subscription_ban_matches_1 (ban_id=?)"}},
		{name: "insert matched plan locks for account", src: "code", class: "periodic", sql: insertMatchLocksSQL(banLockCandidatesForAccountSQL), allowScan: []string{"n"},
			want: []string{"b USING COVERING INDEX idx_subscription_bans_active", "k USING COVERING INDEX idx_plan_renewal_locks_operator (account_id=?)", "m USING INDEX sqlite_autoindex_subscription_ban_matches_1 (ban_id=?)"}},
		{name: "remember card of a plan lock (account_card_fingerprints)", src: "code", class: "periodic", sql: rememberCardOfPlanLockSQL("account_card_fingerprints"),
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)"}},
		{name: "remember card of a plan lock (unlimited_trial_fingerprints)", src: "code", class: "periodic", sql: rememberCardOfPlanLockSQL("unlimited_trial_fingerprints"),
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)"}},
		{name: "remember card of a plan lock (pass_card_fingerprints)", src: "code", class: "periodic", sql: rememberCardOfPlanLockSQL("pass_card_fingerprints"),
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)"}},
		{name: "remember card of a plan lock (prepaid_stripe_payments)", src: "code", class: "periodic", sql: rememberCardOfPlanLockSQL("prepaid_stripe_payments"),
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)"}},
		{name: "remember card of a plan lock (unlimited_subscription_invoices)", src: "code", class: "periodic", sql: rememberCardOfPlanLockSQL("unlimited_subscription_invoices"),
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)"}},
		{name: "remember card of a plan lock (pass_subscription_invoices)", src: "code", class: "periodic", sql: rememberCardOfPlanLockSQL("pass_subscription_invoices"),
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)"}},
		{name: "insert card matched plan locks (account_card_fingerprints)", src: "code", class: "periodic", sql: insertMatchLocksSQL(cardLockCandidatesForAccountSQL("account_card_fingerprints")), allowScan: []string{"n"},
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=?)"}},
		{name: "insert card matched plan locks (unlimited_trial_fingerprints)", src: "code", class: "periodic", sql: insertMatchLocksSQL(cardLockCandidatesForAccountSQL("unlimited_trial_fingerprints")), allowScan: []string{"n"},
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=?)"}},
		{name: "insert card matched plan locks (pass_card_fingerprints)", src: "code", class: "periodic", sql: insertMatchLocksSQL(cardLockCandidatesForAccountSQL("pass_card_fingerprints")), allowScan: []string{"n"},
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=?)"}},
		{name: "insert card matched plan locks (prepaid_stripe_payments)", src: "code", class: "periodic", sql: insertMatchLocksSQL(cardLockCandidatesForAccountSQL("prepaid_stripe_payments")), allowScan: []string{"n"},
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=?)"}},
		{name: "insert card matched plan locks (unlimited_subscription_invoices)", src: "code", class: "periodic", sql: insertMatchLocksSQL(cardLockCandidatesForAccountSQL("unlimited_subscription_invoices")), allowScan: []string{"n"},
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=?)"}},
		{name: "insert card matched plan locks (pass_subscription_invoices)", src: "code", class: "periodic", sql: insertMatchLocksSQL(cardLockCandidatesForAccountSQL("pass_subscription_invoices")), allowScan: []string{"n"},
			want: []string{"l USING INDEX idx_plan_renewal_locks_operator (account_id=?)", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=?)"}},
		{name: "plan lock own signal lookup", src: "code", class: "hot", sql: `SELECT EXISTS(` + ownLockSignalSQL + `)`,
			want: []string{"l USING INDEX idx_plan_renewal_locks_", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=? AND value=?)"}},
		{name: "remember signal of a plan lock", src: "code", class: "hot",
			sql:       `INSERT OR IGNORE INTO plan_lock_signals (lock_id, kind, value, created_at_utc) SELECT s.*, ?4 FROM (` + ownLockSignalSQL + `) s`,
			allowScan: []string{"s"},
			want:      []string{"l USING INDEX idx_plan_renewal_locks_", "g USING COVERING INDEX sqlite_autoindex_plan_lock_signals_1 (lock_id=? AND kind=? AND value=?)"}},
		{name: "plan lock new signal exists", src: "code", class: "hot", sql: planLockSignalNewExistsSQL},
		{name: "insert signal matched plan locks", src: "code", class: "hot", sql: insertMatchLocksSQL(signalLockCandidatesSQL), allowScan: []string{"n"}},
		{name: "bans and locks without sign-ins", src: "code", class: "periodic", sql: bansWithoutSignInsBeforeSQL,
			want: []string{"idx_subscription_bans_active", "idx_plan_renewal_locks_active"}},
		{name: "drop unused plan lock signals", src: "code", class: "admin", sql: dropPlanLockSignalsSQL},
		{name: "record stopped plan subscription", src: "code", class: "periodic", sql: recordStoppedPlanSubscriptionSQL,
			want: []string{"idx_plan_renewal_locks_operator (account_id=? AND plan=?)", "idx_plan_renewal_locks_automatic (stripe_subscription_id=?)"}},
		{name: "direct plan renewal lock", src: "code", class: "admin", sql: planRenewalLockDirectSQL,
			want: []string{"idx_plan_renewal_locks_account (account_id=? AND plan=?)"}},
		{name: "status matched locks", src: "code", class: "admin", allowScan: []string{"subscription_bans"},
			sql:  `SELECT id, account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc, released_at_utc, release_note, ban_id, matched_ban_id, matched_lock_id FROM plan_renewal_locks WHERE matched_lock_id IN (SELECT id FROM plan_renewal_locks WHERE account_id = ?1) AND matched_lock_id > 0 OR matched_ban_id IN (SELECT id FROM subscription_bans WHERE account_id = ?1) AND matched_ban_id > 0 ORDER BY id DESC LIMIT ?2`,
			want: []string{"idx_plan_renewal_locks_matched_lock", "idx_plan_renewal_locks_matched_ban"}},
		{name: "release matched plan locks", src: "code", class: "admin", sql: releaseMatchLocksSQL,
			want: []string{"idx_plan_renewal_locks_active"}},
		{name: "record failed plan payment", src: "code", class: "periodic", sql: recordFailedPlanPaymentSQL,
			want: []string{"o EXISTS USING INDEX idx_plan_renewal_locks_operator (account_id=? AND plan=? AND mode=?)", "n USING COVERING INDEX idx_plan_renewal_locks_operator (account_id=? AND plan=? AND mode=?)"}},
		// --- periodic: repeated plan stops (renewal_locks.go); s (active bans and locks) and stops (the list built from them) are derived tables ---
		{name: "unfinished plan stops", src: "code", class: "periodic", sql: unfinishedPlanStopsSQL, allowScan: []string{"s", "stops"},
			want: []string{"l USING INDEX idx_plan_renewal_locks_active", "idx_unlimited_subscriptions_account (account_id=?)", "idx_pass_subscriptions_account (account_id=?", "idx_plan_renewal_locks_operator (account_id=? AND plan=? AND mode=?)"}},
		// --- periodic: evidence retention and ledger rollup ---
		{name: "retention candidates", class: "periodic", src: "evidence_retention.go",
			sql:  `SELECT lrc.id, lrc.request_id, lrc.ts_utc, EXISTS (SELECT 1 FROM settlement_evidence_archived_credits a WHERE a.request_credit_id = lrc.id) OR EXISTS (SELECT 1 FROM settlement_evidence_archived_unpayable_credits u WHERE u.request_credit_id = lrc.id), COALESCE(h.credit_id <= ?, 0), COALESCE(h.reason, '') FROM ledger_request_credits lrc LEFT JOIN settlement_evidence_retention_holds h ON h.request_id = lrc.request_id WHERE lrc.id > ? ORDER BY lrc.id LIMIT ?`,
			want: []string{"INTEGER PRIMARY KEY"}},
		{name: "retention holds window", class: "periodic", src: "evidence_retention.go",
			sql:  `SELECT request_id, credit_id, reason FROM settlement_evidence_retention_holds WHERE credit_id > ? AND credit_id <= ? ORDER BY credit_id LIMIT ?`,
			want: []string{"idx_serh_credit"}},
		{name: "retention evidence credits", class: "periodic", src: "evidence_retention.go",
			sql: `SELECT * FROM ledger_request_credits WHERE request_id = ? ORDER BY id`, want: []string{"(request_id=?)"}},
		{name: "ledger rollup request walk", class: "periodic", src: "ledger_rollup.go",
			sql:  `SELECT DISTINCT request_id FROM ledger_request_credits WHERE provider_id = ? AND ts_utc < ? AND settlement_id = ? AND request_id > ? ORDER BY request_id LIMIT ?`,
			want: []string{"(provider_id=?"}},
		{name: "ledger rollup payout walk", class: "periodic", src: "ledger_rollup.go",
			sql:  `SELECT id, provider_id, window_end_utc, status, idempotency_key, source_credit_count, gross_credits, provider_credits, operator_credits FROM ledger_payout_ready WHERE id > ? ORDER BY id LIMIT ?`,
			want: []string{"INTEGER PRIMARY KEY"}},
		// SPEC-022 R-15.11a abandoned rule: keyed reads, also inside the
		// roll-up transaction.
		{name: "ledger rollup abandoned payout check", class: "periodic", src: "code", sql: ledgerRollupAbandonedPayoutSQL,
			want: []string{"(provider_id=? AND chain=?)", "payout_attempts_1 (payout_id=?)", "psc USING INTEGER PRIMARY KEY", "idx_cieh_provider_model (provider_id=?)"}},
		{name: "ledger rollup abandoned card-funded payout", class: "periodic", src: "code", sql: ledgerRollupAbandonedCardSQL,
			want: []string{"lrc USING INDEX", "cf EXISTS USING INTEGER PRIMARY KEY"}},
		{name: "ledger rollup evidence wait reason", class: "periodic", src: "ledger_rollup.go",
			srcText: "` SELECT COALESCE((SELECT reason FROM settlement_evidence_retention_holds WHERE request_id = ?), ''), EXISTS (SELECT 1 FROM settlement_evidence_archived_credits a JOIN settlement_evidence_archives sea ON sea.id = a.archive_id WHERE a.request_credit_id IN (`+ph+`) AND sea.status = 'failed'), EXISTS (SELECT 1 FROM settlement_evidence_archived_credits WHERE request_credit_id IN (`+ph+`)), ? > COALESCE((SELECT archived_low_watermark_credit_id FROM settlement_evidence_retention_state WHERE id = 1), 0)`",
			sql:     `SELECT COALESCE((SELECT reason FROM settlement_evidence_retention_holds WHERE request_id = ?), ''), EXISTS (SELECT 1 FROM settlement_evidence_archived_credits a JOIN settlement_evidence_archives sea ON sea.id = a.archive_id WHERE a.request_credit_id IN (?, ?) AND sea.status = 'failed'), EXISTS (SELECT 1 FROM settlement_evidence_archived_credits WHERE request_credit_id IN (?, ?)), ? > COALESCE((SELECT archived_low_watermark_credit_id FROM settlement_evidence_retention_state WHERE id = 1), 0)`,
			want:    []string{"settlement_evidence_retention_holds USING INDEX sqlite_autoindex_settlement_evidence_retention_holds_1 (request_id=?)", "a USING INTEGER PRIMARY KEY"}},
		{name: "ledger rollup abandoned payout span", class: "periodic", src: "code", sql: ledgerRollupAbandonedSpanSQL, want: []string{"USING INDEX idx_lrc_"}},
		{name: "ledger rollup abandoned record", class: "periodic", src: "code", sql: ledgerRollupAbandonedMarkSQL, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "ledger rollup abandoned card-funded request", class: "periodic", src: "ledger_rollup_abandoned.go",
			srcText: "`SELECT COUNT(*) FROM card_funded_request_credits WHERE request_credit_id IN (`+ph+`)`",
			sql:     `SELECT COUNT(*) FROM card_funded_request_credits WHERE request_credit_id IN (?, ?)`, want: []string{"INTEGER PRIMARY KEY"}},
		// SPEC-022 R-15.12 finality retention: the rowid walk reads outside
		// any write lock; each delete is a primary-key lookup.
		{name: "finality retention walk", class: "periodic", sql: finalityRetentionWalkSQL,
			want: []string{"f USING INTEGER PRIMARY KEY (rowid>?)", "a USING INTEGER PRIMARY KEY (rowid=?)", "rl USING COVERING INDEX idx_request_log_request_id_id (request_id=?)"}},
		{name: "finality retention delete", class: "periodic", sql: finalityRetentionDeleteSQL,
			want: []string{"sqlite_autoindex_settlement_evidence_archived_finality_1 (account_scope_hash=? AND request_id=?)", "SEARCH a USING INTEGER PRIMARY KEY (rowid=?)", "rl USING COVERING INDEX idx_request_log_request_id_id (request_id=?)"}},
		{name: "finality retention mark", class: "periodic", sql: finalityRetentionMarkSQL},
		{name: "finality retention presence", class: "periodic", sql: finalityRetentionPresentSQL,
			want: []string{"sqlite_autoindex_settlement_evidence_archived_finality_1 (account_scope_hash=? AND request_id=?)"}},
		// SPEC-022 R-15.13 never-payable archive: the holds walk by credit id,
		// the per-request facts, and the force-credit marker lookup.
		{name: "unpayable archive holds walk", class: "periodic", sql: unpayableHoldsWalkSQL,
			want: []string{"idx_serh_credit (credit_id>?)"}},
		{name: "unpayable archive credit facts", class: "periodic", sql: unpayableCreditFactsSQL},
		{name: "unpayable archive marker lookup", class: "periodic", src: "terminal_hold_archive.go",
			sql:  `SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id = ?`,
			want: []string{"INTEGER PRIMARY KEY"}},
		{name: "unpayable archive markers of a request", class: "periodic", src: "terminal_hold_archive.go",
			sql:  `SELECT (SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = ?), (SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits WHERE request_id = ? AND archive_id = ?)`,
			want: []string{"idx_seauc_request (request_id=?)"}},
		{name: "evidence archive pending of kind", class: "periodic", src: "evidence_retention.go",
			sql:  `SELECT id, file_name, status, sha256, size_bytes, request_count, row_counts_json, cutoff_window_end_utc, created_at_utc, min_credit_id FROM settlement_evidence_archives WHERE status IN ('exported','offhost_verified') AND kind = ? ORDER BY id LIMIT 1`,
			want: []string{"idx_sea_status"}},
		{name: "finality retention max rowid", class: "periodic", src: "finality_retention.go",
			sql: `SELECT MAX(rowid) FROM settlement_evidence_archived_finality`},
		{name: "finality retention pending archive", class: "periodic", src: "finality_retention.go",
			sql:  `SELECT id, file_name, status, sha256, size_bytes, row_count, row_counts_json, cutoff_utc, walk_from_rowid, created_at_utc FROM settlement_finality_archives WHERE status IN ('exported', 'verified') ORDER BY id LIMIT 1`,
			want: []string{"idx_sfa_status"}},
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
		// --- periodic: Pass nonstop rule (pass_nonstop.go) ---
		{name: "pass nonstop subscriptions", src: "code", class: "periodic", sql: passNonstopSubsSQL, want: []string{"INTEGER PRIMARY KEY (rowid>?)"}},
		{name: "pass nonstop served hours", src: "code", class: "periodic", sql: passNonstopServedSQL, want: []string{"(account_id=? AND hour_bucket_ms>? AND hour_bucket_ms<?)"}},
		{name: "pass nonstop refused hours", src: "code", class: "periodic", sql: passNonstopRefusedSQL, want: []string{"(account_id=? AND hour_bucket_ms>? AND hour_bucket_ms<?)"}},
		{name: "pass nonstop day seen", src: "code", class: "periodic", sql: passNonstopSeenSQL, want: []string{"(account_id=? AND day_start_ms=?)"}},
		{name: "pass nonstop repeat", src: "code", class: "periodic", sql: passNonstopRecentSQL, want: []string{"idx_pass_pace_events_account"}},
		{name: "pass nonstop exemption", src: "code", class: "periodic", sql: passNonstopExemptSQL, want: []string{"idx_pass_nonstop_exemptions_account"}},
		{name: "pass pace owner", src: "code", class: "periodic", sql: passPaceOwnerSQL, want: []string{"idx_pass_pace_events_account"}},
		{name: "pass nonstop stopped", src: "code", class: "periodic", sql: passNonstopStoppedSQL, want: []string{"idx_pass_nonstop_non_renewals_account"}},
		{name: "pass nonstop warned", src: "code", class: "periodic", sql: passNonstopWarnedSQL, want: []string{"idx_pass_pace_events_account"}},
		{name: "pass nonstop notices", src: "code", class: "periodic", sql: passNonstopNoticesSQL, want: []string{"idx_pass_pace_events_nonstop"}},
		{name: "pass nonstop day prune", src: "code", class: "periodic", sql: passNonstopPruneSQL, want: []string{"idx_pass_nonstop_days_day"}},
		{name: "pass paced refusal prune", src: "code", class: "periodic", sql: passPacedPruneSQL, want: []string{"idx_pass_paced_hourly_hour"}},
		// --- Pass waitlist (pass_waitlist.go) ---
		{name: "pass waitlist line", src: "code", class: "periodic", sql: passLineSQL, want: []string{"idx_pass_waitlist_line", "idx_pass_waitlist_friends_account", "idx_aa_referrer"}},
		{name: "pass waitlist held seats", src: "code", class: "hot", sql: passHeldSeatsSQL, want: []string{"idx_pass_waitlist_offers_tier"}},
		{name: "pass waitlist open offer", src: "code", class: "hot", sql: passOpenOfferSQL, want: []string{"idx_pass_waitlist_offers_open"}},
		{name: "pass waitlist friend", src: "code", class: "hot", sql: passFriendToCountSQL, want: []string{"(referred_account_id=?)", "(friend_account_id=?)"}},
		{name: "pass waitlist welcome", src: "code", class: "periodic", sql: passWelcomeSQL, want: []string{"idx_pass_waitlist_line"}},
		{name: "pass waitlist notices", src: "code", class: "periodic", sql: passWaitlistNoticesSQL, want: []string{"idx_pass_waitlist_notices_kind"}},
		{name: "pass waitlist next notice", src: "code", class: "periodic", sql: passWaitlistNoticeSQL, want: []string{"n USING INTEGER PRIMARY KEY (rowid>?)"}},
		{name: "pass waitlist welcomes sent", src: "code", class: "periodic", sql: passWelcomesSentSQL, want: []string{"idx_pass_waitlist_notices_kind"}},
		{name: "pass waitlist open offers", src: "code", class: "periodic", sql: passOpenOffersSQL, want: []string{"idx_pass_waitlist_offers_tier"}},
		{name: "pass sale", src: "code", class: "hot", sql: passSaleSQL, want: []string{"sqlite_autoindex_pass_sales_1", "idx_pass_sale_purchases_sale"}},
		{name: "pass sale has number", src: "code", class: "hot", sql: passHasNumberSQL, want: []string{"(account_id=? AND tier=?)"}},
		{name: "pass sale offers made", src: "code", class: "periodic", sql: passOffersMadeSQL, want: []string{"idx_pass_waitlist_offers_sale"}},
		{name: "pass sale notice", src: "code", class: "periodic", sql: passSaleNoticeSQL, want: []string{"idx_pass_waitlist_line"}},
		{name: "pass waitlist connect again", src: "code", class: "periodic", sql: passConnectAgainSQL, want: []string{"idx_pass_waitlist_notices_kind"}},
		{name: "pass waitlist unchecked", src: "code", class: "periodic", sql: passUncheckedSQL, want: []string{"INTEGER PRIMARY KEY (rowid>?)"}},
		{name: "pass waitlist waits", src: "code", class: "hot", sql: passWaitsSQL, want: []string{"(account_id=? AND tier=?)", "idx_pass_subscriptions_account"}},
		{name: "pass waitlist renewing seats", src: "code", class: "hot", sql: passLapsedSeatsSQL, want: []string{"idx_pass_subscriptions_tier_status"}},
		{name: "pass leaderboard", src: "code", class: "periodic", sql: passBoardSQL, want: []string{"idx_pass_waitlist_friends_time", "(referred_account_id=?)"}},
		{name: "pass leaderboard standing", src: "code", class: "hot", sql: passBoardMayRankSQL, want: []string{"idx_account_freezes_active", "idx_subscription_bans_active"}},
		{name: "pass leaderboard recent", src: "code", class: "periodic", sql: passBoardRecentSQL, want: []string{"idx_pass_waitlist_friends_time"}},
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
		// --- affiliate settlement (affiliate_queue.go, every few seconds) ---
		{name: "affiliate reversal batch", src: "code", class: "periodic", sql: affiliateReversalBatchSQL, want: []string{"idx_prepaid_stripe_events_pi"}},
		{name: "affiliate reversal of one referrer", src: "code", class: "periodic", sql: affiliateReversalReferrerSQL, want: []string{"idx_acl_referrer_status"}},
		{name: "affiliate accrual of one fee", src: "code", class: "periodic", sql: unlimitedAccrualSQL, want: []string{"idx_prepaid_stripe_events_pi"}},
		// p is the bounded batch of new fees, read by primary key.
		{name: "affiliate new plan fees", src: "code", class: "periodic", sql: affiliateEnqueueCommissionsSQL, allowScan: []string{"p"}},
		{name: "affiliate queue due", src: "code", class: "periodic", sql: affiliateDueSQL, want: []string{"idx_affiliate_queue_due"}},
		{name: "affiliate queue finish", class: "periodic", src: "affiliate_queue.go", sql: `DELETE FROM affiliate_queue WHERE id = ?`},
		{name: "buyer gift unnamed payer", src: "code", class: "periodic", sql: buyerGiftUnnamedPayerSQL},
		{name: "affiliate mature", src: "code", class: "periodic", sql: affiliateMatureSQL, want: []string{"idx_acl_pending_mature"}},
		{name: "affiliate debts", src: "code", class: "periodic", sql: affiliateDebtSQL, want: []string{"idx_acl_owed", "idx_acl_referrer_status", "idx_al_referrer_status"}},
		{name: "affiliate freed usage", src: "code", class: "periodic", sql: affiliateFreedPaygSQL, want: []string{"idx_apt_over_crypto", "(referred_account_id=?)"}},
		{name: "affiliate newest balance fee", src: "code", class: "periodic", sql: affiliateNewestFeeSQL, want: []string{"(account_id=?)"}},
		{name: "affiliate card usage row of the day", class: "hot", src: "affiliate_commissions.go",
			sql: `
UPDATE affiliate_commission_ledger
   SET spend_credits = spend_credits + ?1, commission_credits = commission_credits + ?2, mature_at_utc = ?3
 WHERE id = (SELECT MAX(id) FROM affiliate_commission_ledger WHERE kind = 'card_usage' AND referred_account_id = ?4)
   AND status = 'pending' AND reversed_at_utc = '' AND rate_bps = ?5 AND substr(accrued_at_utc, 1, 10) = ?6`, want: []string{"idx_acl_card_usage"}},
		{name: "affiliate payg total", class: "hot", src: "affiliate_commissions.go",
			sql: `SELECT commission_credits FROM affiliate_payg_totals WHERE referred_account_id = ?`, want: []string{"(referred_account_id=?)"}},
		{name: "affiliate usage term", class: "hot", src: "affiliate_commissions.go",
			sql: `SELECT started_at_utc FROM affiliate_payg_terms WHERE referred_account_id = ?`, want: []string{"(referred_account_id=?)"}},
		{name: "affiliate returned payment", class: "hot", src: "affiliate_commissions.go",
			sql: `
SELECT COALESCE((SELECT c.price_credits FROM plan_fee_charges c WHERE c.account_id = ?1 AND c.idempotency_key = ?2 AND c.idempotency_key <> ''), 0),
       COALESCE((SELECT r.restore_credits FROM plan_fee_charges c JOIN plan_fee_revocations r ON r.charge_id = c.id
                  WHERE c.account_id = ?1 AND c.idempotency_key = ?2 AND c.idempotency_key <> ''), 0),
       COALESCE((SELECT returned_credits FROM affiliate_payment_returns WHERE payment_intent_id = ?3), 0)`, want: []string{"idx_plan_fee_charges_idem", "(payment_intent_id=?)"}},
		{name: "affiliate newest card usage", class: "hot", src: "affiliate_commissions.go",
			sql: `
SELECT id, accrued_at_utc FROM affiliate_commission_ledger
 WHERE kind = 'card_usage' AND referred_account_id = ? AND reversed_at_utc = '' AND spend_credits > 0
 ORDER BY id DESC LIMIT 1`, want: []string{"idx_acl_card_usage"}},
		{name: "affiliate row to reverse", class: "periodic", src: "affiliate_commissions.go",
			sql: `
SELECT kind, referred_account_id, spend_credits, commission_credits, settled_credits, reversed_credits, owed_credits, status
  FROM affiliate_commission_ledger WHERE id = ?`, want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "affiliate available commission", class: "periodic", src: "affiliate_commissions.go",
			sql: `
SELECT COALESCE((SELECT SUM(commission_credits - settled_credits) FROM affiliate_ledger WHERE referrer_account_id = ?1 AND status = 'available'), 0)
     + COALESCE((SELECT SUM(commission_credits - settled_credits) FROM affiliate_commission_ledger WHERE referrer_account_id = ?1 AND status = 'available'), 0)`, want: []string{"idx_al_referrer_status", "idx_acl_referrer_status"}},
		{name: "affiliate collected debt", class: "periodic", src: "affiliate_commissions.go",
			sql: `UPDATE affiliate_commission_ledger SET owed_credits = owed_credits - ? WHERE id = ?`, want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "affiliate blocked row", class: "periodic", src: "affiliate_commissions.go",
			sql: `
UPDATE affiliate_commission_ledger
   SET status = CASE WHEN settled_credits > 0 THEN 'converted' ELSE 'void' END,
       commission_credits = CASE WHEN settled_credits > 0 THEN settled_credits ELSE commission_credits END,
       reversed_at_utc = CASE WHEN settled_credits > 0 THEN '' ELSE ? END, settlement_ref = 'blocked_attribution'
 WHERE id = ?`, want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "affiliate cursor", class: "periodic", src: "affiliate_queue.go",
			sql: `SELECT value FROM affiliate_cursors WHERE name = ?`, want: []string{"(name=?)"}},
		// The derived table is the bounded batch of new fees.
		{name: "affiliate last plan fee", class: "periodic", src: "affiliate_queue.go",
			sql: `
SELECT COALESCE(MAX(id), ?1) FROM (SELECT id FROM plan_fee_charges WHERE id > ?1 ORDER BY id LIMIT ?2)`, want: []string{"INTEGER PRIMARY KEY (rowid>?)"}, allowScan: []string{"(subquery-2)", "(subquery-1)"}},
		{name: "affiliate first payment", class: "periodic", src: "affiliate_commissions.go",
			srcText: "`\nSELECT COALESCE(MIN(p.period_start_ms), 0) FROM plan_fee_charges p\n WHERE p.account_id = ? AND p.funding <> 'operator_grant'\n   AND NOT EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE `+unlimitedTrialInvoiceMatchSQL+`)`", want: []string{"idx_plan_fee_charges_account_end"}},
		{name: "affiliate available rows", class: "periodic", src: "affiliate.go",
			sql: `
SELECT 'affiliate_ledger' AS src, id, commission_credits, settled_credits, referred_account_id
  FROM affiliate_ledger
 WHERE referrer_account_id = ?1
   AND status = 'available'
   AND settled_credits < commission_credits
UNION ALL
SELECT 'affiliate_commission_ledger', id, commission_credits, settled_credits, referred_account_id
  FROM affiliate_commission_ledger
 WHERE referrer_account_id = ?1
   AND status = 'available'
   AND settled_credits < commission_credits
 ORDER BY 1, 2`, want: []string{"idx_al_referrer_status", "idx_acl_referrer_status"}},
		{name: "affiliate owed by one referrer", class: "hot", src: "affiliate.go",
			sql: `SELECT COALESCE(SUM(owed_credits), 0) FROM affiliate_commission_ledger WHERE referrer_account_id = ? AND owed_credits > 0`, want: []string{"idx_acl_owed"}},
		{name: "affiliate returned spend", class: "hot", src: "affiliate_commissions.go",
			sql: `
UPDATE affiliate_commission_ledger
   SET spend_credits = ?, commission_credits = ?, reversed_credits = ?, owed_credits = ?, status = ?,
       reversed_at_utc = ?, settlement_ref = CASE WHEN ? <> '' THEN ? ELSE settlement_ref END
 WHERE id = ?`, want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "affiliate partner check", class: "hot", src: "affiliate_commissions.go",
			sql: `SELECT EXISTS(SELECT 1 FROM partners WHERE account_id = ?)`, want: []string{"(account_id=?)"}},
		{name: "affiliate referral check", class: "hot", src: "affiliate_commissions.go",
			sql: `SELECT EXISTS(SELECT 1 FROM affiliate_attributions WHERE referred_account_id = ?)`, want: []string{"(referred_account_id=?)"}},
		{name: "affiliate dashboard totals", class: "hot", src: "affiliate_commissions.go",
			sql: `
SELECT COALESCE(SUM(CASE WHEN status = 'pending' THEN commission_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'available' THEN commission_credits - settled_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status <> 'void' AND kind <> 'payout_return' THEN commission_credits - reversed_credits ELSE 0 END), 0)
  FROM affiliate_commission_ledger WHERE referrer_account_id = ?`, want: []string{"idx_acl_referrer_status"}},
		{name: "affiliate dashboard entries", class: "hot", src: "affiliate_commissions.go",
			sql: `
SELECT id, kind, referred_account_id, spend_credits, rate_bps, commission_credits, settled_credits, reversed_credits, status, accrued_at_utc, mature_at_utc
  FROM affiliate_commission_ledger WHERE referrer_account_id = ? AND kind <> 'payout_return' ORDER BY id DESC LIMIT ?`, want: []string{"(referrer_account_id=?"}},
		{name: "affiliate card funds", class: "hot", src: "affiliate_commissions.go",
			sql: `
SELECT COALESCE((SELECT SUM(credited_credits - clawback_offset_credits - refunded_credits) FROM prepaid_stripe_payments WHERE account_id = ?1), 0)
     - COALESCE((SELECT SUM(clawed_back_credits + shortfall_credits) FROM prepaid_stripe_disputes WHERE account_id = ?1 AND status IN ('open', 'lost')), 0)
     - COALESCE((SELECT SUM(spend_credits) FROM affiliate_commission_ledger WHERE kind = 'card_usage' AND referred_account_id = ?1), 0)
     - COALESCE((SELECT over_card_spend_credits FROM affiliate_payg_totals WHERE referred_account_id = ?1), 0)`,
			want: []string{"idx_acl_card_usage"}},
		{name: "buyer gift returns", src: "code", class: "periodic", sql: buyerGiftReturnsSQL, want: []string{"idx_prepaid_stripe_disputes_acct_pi_status"}},
		{name: "buyer gift of one top-up", src: "code", class: "periodic", sql: buyerGiftTopupSQL},
		{name: "buyer gift first top-up", src: "code", class: "periodic", sql: firstCardTopupSQL},
		{name: "buyer gift payer reused", src: "code", class: "periodic", sql: buyerGiftPayerReusedSQL, args: []any{"a", "[]"},
			// The CTEs hold the few payers of one account; json_each reads them.
			allowScan: []string{"mine", "others", "json_each"}},
		{name: "buyer gift payer lookup", class: "periodic", src: "affiliate_buyer_gifts.go",
			sql: `
SELECT EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ? AND card_fingerprint = ''
               AND ((card_lookup_method_id <> '' AND card_lookup_tries < ?) OR created_at_utc > ?))`, want: []string{"(account_id=?"}},
		{name: "buyer gift payer reused earlier", src: "code", class: "periodic", sql: buyerGiftPayerReusedEarlierSQL, args: []any{"a", "[]", "2026-01-01T00:00:00Z"},
			allowScan: []string{"mine", "others", "json_each"}},
		{name: "buyer gift payer reused later", src: "code", class: "periodic", sql: buyerGiftPayerReusedLaterSQL, args: []any{"a", "[]", "2026-01-01T00:00:00Z"},
			allowScan: []string{"mine", "others", "json_each"}},
		{name: "buyer gift shared payers", src: "code", class: "periodic", sql: buyerGiftSharedPayersSQL, want: []string{"(account_id=?"}},
		{name: "buyer gift for dedupe", class: "periodic", src: "affiliate_buyer_gifts.go",
			sql: `
SELECT credits - taken_credits - collected_credits, granted_at_utc, status = 'granted' FROM affiliate_buyer_gifts WHERE account_id = ?`, want: []string{"(account_id=?)"}},
		{name: "buyer gift github age", class: "hot", src: "affiliate_buyer_gifts.go",
			sql: `
SELECT COALESCE(a.github_created_at_utc, '') FROM account_github_links l
  LEFT JOIN account_github_ages a ON a.account_id = l.account_id AND a.github_user_id = l.github_user_id
 WHERE l.account_id = ? AND l.github_user_id > 0`, want: []string{"(account_id=?)"}},
		{name: "promo credit after the buyer gift", class: "periodic", src: "code", sql: laterPromoCreditSQL,
			want: []string{"idx_pce_account", "idx_promo_credit_clawbacks_acct"}, allowScan: []string{"gift"}},
		{name: "buyer gift pass cards", class: "periodic", src: "affiliate_buyer_gifts.go",
			sql: `SELECT DISTINCT card_fingerprint FROM pass_subscription_invoices WHERE account_id = ? AND card_fingerprint <> ''`, want: []string{"idx_pass_sub_invoices_account"}},
		{name: "buyer gifts of a shared payer", class: "periodic", src: "affiliate_buyer_gifts.go",
			sql: `
SELECT COUNT(*) FROM affiliate_buyer_gifts g JOIN affiliate_attributions aa ON aa.referred_account_id = g.account_id
 WHERE g.payer_ref = ?1 AND g.payer_ref <> '' AND g.granted_at_utc >= ?2 AND aa.referrer_account_id = ?3 AND g.account_id <> ?4`, want: []string{"idx_affiliate_buyer_gifts_payer"}},
		{name: "buyer gift returned", class: "periodic", src: "affiliate_buyer_gifts.go",
			sql: `
UPDATE affiliate_buyer_gifts
   SET taken_credits = ?, collected_credits = ?, returned_credits = ?, returned_final = ?, updated_at_utc = ?
 WHERE account_id = ?`, want: []string{"(account_id=?)"}},
		{name: "buyer gift summary", class: "hot", src: "affiliate_buyer_gifts.go",
			sql: `
SELECT credits, taken_credits, collected_credits, status = 'granted' AND returned_credits < credits, granted_at_utc FROM affiliate_buyer_gifts WHERE account_id = ?`, want: []string{"(account_id=?)"}},
		{name: "affiliate queue retry", class: "periodic", src: "affiliate_queue.go",
			sql: `UPDATE affiliate_queue SET due_ms = ? WHERE id = ?`, want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "buyer gift blocked", class: "periodic", src: "affiliate_buyer_gifts.go",
			sql: `
UPDATE affiliate_buyer_gifts
   SET status = 'blocked', taken_credits = taken_credits + MIN(?1, credits - taken_credits - collected_credits)
 WHERE account_id = ?2`, want: []string{"(account_id=?)"}},
		{name: "buyer gift waiting", class: "hot", src: "affiliate_buyer_gifts.go",
			srcText: "`\nSELECT EXISTS(SELECT 1 FROM affiliate_queue WHERE account_id = ?1 AND kind = '`+affiliateQueueGiftTopup+`')\n    OR EXISTS(SELECT 1 FROM pending_promo_grants WHERE account_id = ?1 AND status = 'pending' AND is_first_purchase = 1)`", want: []string{"idx_affiliate_queue_account"}},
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
	// The payout pipeline tables the ledger rollup's abandoned rule reads.
	createAbandonedRuleTables(t, store.db)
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
// planLowCardinalityColumns are flag columns: an index search constrained
// by these alone walks most of the table (planWeakSearch).
var planLowCardinalityColumns = map[string]bool{
	"quarantined": true,
	"settled":     true,
	"counted":     true,
}

// planSrcValues gives the SQL of the Go values joined into srcText
// statements (planResolve).
var planSrcValues = map[string]string{
	"accountFrozenSQL":                accountFrozenSQL,
	"prepaidRequestRowsSQL":           prepaidRequestRowsSQL,
	"affiliateQueueGiftTopup":         "gift_topup",
	"unlimitedTrialInvoiceMatchSQL":   unlimitedTrialInvoiceMatchSQL,
	`sqliteTimeBefore("ts_utc")`:      sqliteTimeBefore("ts_utc"),
	"prkRetentionEligibleSQL":         prkRetentionEligibleSQL,
	"routedHoldRetentionEligibleSQL":  routedHoldRetentionEligibleSQL,
	"ph":                              "?, ?",
	"requestAttemptMatchPredicateSQL": requestAttemptMatchPredicateSQL,
}

var planCoordinatorDeleteAllow = map[string]string{
	"subscription_ban_signals":            "small: cards and sign-in hashes of active bans only",
	"plan_lock_signals":                   "small: cards and sign-in hashes of active non-renewals only",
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

// TestQueryPlanInventoryCoordinatorWrites plans every UPDATE/DELETE
// statement of the billing and request_log packages (both write
// coordinator.db) and of the route-snapshot journal, without statistics and
// after ANALYZE.
func TestQueryPlanInventoryCoordinatorWrites(t *testing.T) {
	dbs := openPlanInventoryDBs(t)
	stats := openPlanInventoryDBs(t)
	planFillAndAnalyze(t, stats[""], 1000, planFinishedRows)
	planFillAndAnalyze(t, stats["journal"], 1000, planFinishedRows)
	assertWritesPlanned(t, []string{".", "../requestlog"},
		[]*sql.DB{dbs[""], dbs["journal"]}, []*sql.DB{stats[""], stats["journal"]},
		planResolve(t, planInventoryCoordinator()), planCoordinatorWriteAllow, planCoordinatorDynamicWriteAllow)
}

// planCoordinatorDynamicWriteAllow lists UPDATE/DELETE statements that are
// assembled at run time (or reference TEMP tables or another store), each
// with the reason its write is bounded.
var planCoordinatorDynamicWriteAllow = map[string]string{
	"account_closure.go: UPDATE account_closures SET owned_provider = 1 WHERE account #949f8fe4":               "account closure (admin)",
	"account_closure.go: `DELETE FROM `+t[0]+` WHERE `+t[1]+` = ?` #3476e128":                                  "account closure (admin): each table by its account column",
	"account_closure.go: `UPDATE prepaid_stripe_payments SET card_lookup_method_id =  #36009fb6":               "account closure (admin), by account_id",
	"ad_conversions.go: ` UPDATE ad_conversion_outbox SET status = ?, last_error = ' #2a20ab70":                "outbox sweep over idx_ad_conv_outbox_due (status, next_attempt_at_utc) for fixed providers",
	"allowance_day_totals.go: `UPDATE allowance_day_totals SET ` + strings.Join(sets, \", \" #d9ab18f0":        "columns from a fixed list; keyed by (account_id, day), the primary key",
	"card_funding_review.go: ` UPDATE card_funded_request_credits SET resolution = ?2, de #b6f8a0c6":           "operator card-funding decision over a bounded credit id range",
	"card_payment_holds.go: ` UPDATE card_hold_reasons SET ended_at_utc = ` + sqliteNowT #1d026e5c":            "open card holds; own() scopes it to one account, except the startup refresh in ensureCardFundedCreditTriggers (bounded: rows are per held account)",
	"card_payment_holds.go: `UPDATE card_hold_reasons SET lost_paged_at_utc = ? WHERE id #62c7af71":            "by id list, the primary key",
	"card_payment_holds.go: `UPDATE card_hold_reasons SET paged_at_utc = ?, paged_provid #ab297a4b":            "by id list, the primary key",
	"card_topup_limits.go: ` UPDATE card_topup_reservations SET status = ?, updated_at_ #4a5456f3":             "by checkout session or reservation id, both indexed",
	"evidence_retention.go: `DELETE FROM `+table+` WHERE id = ?` #5dce793b":                                    "by id, the primary key, on fixed evidence tables",
	"terminal_hold_archive.go: `DELETE FROM `+table+` WHERE id = ?` #5dce793b":                                 "by id, the primary key, on fixed evidence tables (SPEC-022 R-15.13)",
	"recovery.go: ` UPDATE ledger_request_credits SET quarantined = 1, quarant #c1e30351":                      "keyed by candidate credit ids (recoveryIDClause); the inventory entry \"recovery orphan quarantine\" pins the primary-key plan",
	"relay_blind_outcome_migration.go: UPDATE sqlite_master SET sql = replace(sql, ?, ?) WHERE type #41284a7b": "one-time schema rewrite under writable_schema",
	"routed_charge_rollup.go: `DELETE FROM `+tbl #f5b3bba8":                                                    "rollup rebuild clears its own fixed tables",
	"seller_freeze.go: `UPDATE seller_accounts SET trust_level=CASE WHEN track='ope #9be71d43":                 "keyed by the seller account primary key",
	"seller_ledger.go: `UPDATE seller_worker_controls SET ` + set + `,actor=?,reaso #ebc6ebd8":                 "keyed by treasury, the primary key; set clause from fixed columns",
	"settlement.go: UPDATE ledger_request_credits SET settled = 1, settlement_id #3f3b80a6":                    "joins the TEMP eligible set of the running settlement, keyed by provider and id",
	"settlement_output.go: ` UPDATE ledger_request_credits SET quarantined = 1, quarant #86822c94":             "settlement output quarantine keyed by request ids",
	"store.go: DELETE FROM request_idempotency_keys WHERE rowid IN ( #44b8ca5e":                                "request_log retention: rowid batches built by the caller",
	"store.go: DELETE FROM request_log WHERE rowid IN ( #58f9049a":                                             "request_log retention: rowid batches built by the caller",
	"unlimited_subscription.go: `UPDATE promo_redemptions SET status = ?, updated_at_utc = ? #ad41ff43":        "Stripe webhook; keyed by the invoice set of one payment intent",
	"usage_source_migration.go: UPDATE sqlite_master SET sql = replace(sql, ?, ?) WHERE type #a129cd1f":        "one-time schema rewrite under writable_schema",
}

// recoveryValuesScan is what a VALUES-keyed recovery batch read may scan:
// the batch's own bound keys (the CTE k and its constant rows), never a
// table.
var recoveryValuesScan = []string{"k", fmt.Sprint(recoverLedgerBatchRows)}

// planCoordinatorWriteAllow lists UPDATE/DELETE statements that may scan,
// keyed by planWriteKey (file, opening text and a hash of the statement).
var planCoordinatorWriteAllow = map[string]string{
	// One-time or version-gated migrations and operator commands.
	"earnings_rollup.go: UPDATE provider_earnings_rollup_buckets SET ageing_credits = #9260144a":        "runs only when the rollup definition changes",
	"prepaid_stripe.go: UPDATE prepaid_stripe_auto_recharge SET tracked_failures = c #55497541":         "startup adoption; one row per account with auto-recharge",
	"store.go: UPDATE ledger_reconciliation_runs SET recovery_phase='orphan #1a0c07b8":                  "startup column migration; one row per recovery run",
	"store.go: UPDATE ledger_request_credits SET charged_prompt_tokens = pr #107b03dc":                  "one-time backfill (runBillingMaintenanceOnce)",
	"store.go: UPDATE ledger_request_credits SET provider_reported_prompt_t #56caf241":                  "one-time backfill (runBillingMaintenanceOnce)",
	"store.go: WITH ranked AS ( SELECT id, (ROW_NUMBER() OVER ( PARTITION B #4f42f094":                  "operator backfill-attempt-n command, run once",
	"unlimited_subscription.go: UPDATE unlimited_subscription_invoices SET invoice_kind = CA #1284f478": "backfill in the same transaction that adds the column",
	// Single-row tables, and partial indexes over in-flight rows.
	"affiliate.go: UPDATE affiliate_ledger SET status = 'void', settlement_ref  #5b754290":          "walks idx_al_pending_mature, which holds pending entries only",
	"card_topup_limits.go: UPDATE card_topup_reservations SET status = 'released', upda #c8a8bd03":  "walks idx_card_topup_reservations_open, which holds open reservations only",
	"evidence_retention.go: UPDATE settlement_evidence_retention_state SET lap_overdue_r #afb376d2": "single state row",
	"key_budget.go: DELETE FROM prepaid_key_spend_alerts WHERE status IN ('deliv #6ef5f6a1":         "rows per key and threshold crossed, pruned; see the inventory entry",
	"prepaid.go: UPDATE prepaid_payments SET checked_at_utc = ? WHERE status  #aee3a9a6":            "walks idx_prepaid_payments_pending, which holds pending payments only",
	// Admin or rare operator paths.
	"account_closure.go: DELETE FROM partner_application_terms WHERE application_id I #337ac9c0": "account closure (admin); partner applications are few",
	// Bounded only after `coordinator migrate-indexes --ledger-indexes`
	// builds idx_lrc_settlement_request (operator-run, never automatic);
	// TestQueryPlanLedgerCreditIndexes pins the plan with it.
	"payout.go: UPDATE ledger_request_credits SET settled = 0, settlement_id #157ea440": "operator payout void; bounded by idx_lrc_settlement_request once --ledger-indexes has run",
}

// TestPlanPackageWritesFixture pins the write sweep's parser: statements
// after a concatenation are still found, consts fold into table names, and
// a statement extended with += (variable or field) is dynamic.
func TestPlanPackageWritesFixture(t *testing.T) {
	got := map[string]bool{} // folded sql (or Go source for dynamic) -> dynamic
	for _, w := range planPackageWrites(t, "testdata/planwrites") {
		if w.sql == "" {
			got[w.src] = true
		} else {
			got[w.sql] = false
		}
	}
	want := map[string]bool{
		"DELETE FROM t WHERE a = ?":        false,
		"UPDATE t SET b = 1 WHERE a = ?":   false,
		"UPDATE t SET b = 2 WHERE a = ?":   false,
		`"DELETE FROM t WHERE a = ?"`:      true,
		`"UPDATE t SET b = 3 WHERE a = ?"`: true,
	}
	for k, dyn := range want {
		if d, ok := got[k]; !ok || d != dyn {
			t.Errorf("statement %q: found=%v dynamic=%v, want dynamic=%v (all: %v)", k, ok, d, dyn, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("found %d statements, want %d: %v", len(got), len(want), got)
	}
}

// planPlaceholders returns n comma-separated placeholders, the shape of an
// id-list clause (recoveryIDClause) at its production batch size: the
// planner's choice between the primary key and a flag index depends on the
// list length.
func planPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// TestQueryPlanLedgerCreditIndexes plans the payout and ledger rollup readers
// on the schema after `coordinator migrate-indexes --ledger-indexes`, without
// statistics, as production runs (no sqlite_stat1). After ANALYZE over
// synthetic rows the choice follows the fake distribution, so that mode is
// left to the inventory, which only forbids scans. The inventory itself plans
// them on the default schema, where they still walk the provider's credits.
func TestQueryPlanLedgerCreditIndexes(t *testing.T) {
	db := openPlanInventoryDBs(t)[""]
	if err := EnsureLedgerCreditIndexes(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]string{
		"ledger rollup request walk": `SELECT DISTINCT request_id FROM ledger_request_credits WHERE provider_id = ? AND ts_utc < ? AND settlement_id = ? AND request_id > ? ORDER BY request_id LIMIT ?`,
		// payout.go source re-check void, verbatim.
		"payout void release": `
UPDATE ledger_request_credits
   SET settled = 0,
       settlement_id = NULL,
       updated_at_utc = ?
 WHERE settlement_id = ?
   AND NOT (
       settled = 1
       AND provider_id = ?
       AND ts_utc < ?
       AND EXISTS (
           SELECT 1
             FROM spec022_payable_request_credits payable
            WHERE payable.id = ledger_request_credits.id
       )
   )
   AND settled = 0`,
		"payout source credits": `SELECT lrc.id FROM ledger_request_credits lrc WHERE lrc.provider_id = ? AND lrc.settled = 1 AND lrc.settlement_id = ?`,
		// payout.go source re-check void: queues the credits it unlinks.
		"payout void recheck queue":                  queueSettlementQuarantineRecheckSQL + `lrc.settlement_id = ? AND lrc.settled = 0 AND lrc.quarantined = 0`,
		"ledger rollup abandoned card-funded payout": ledgerRollupAbandonedCardSQL,
		"ledger rollup abandoned payout span":        ledgerRollupAbandonedSpanSQL,
	} {
		plan := strings.Join(planDetails(t, db, q, planArgs(q)...), "\n")
		if !strings.Contains(plan, "idx_lrc_settlement_request (settlement_id=?") {
			t.Errorf("%s: want idx_lrc_settlement_request, plan:\n%s", name, plan)
		}
	}
}
