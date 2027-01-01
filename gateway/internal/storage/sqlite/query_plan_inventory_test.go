package sqlite

import (
	"database/sql"
	"testing"
)

// Epic #355 query-plan gate for gateway.db: every hot-path and periodic
// statement below must keep an indexed plan, both on the freshly migrated
// schema (production has no sqlite_stat1) and after ANALYZE over synthetic
// rows. A new hot or periodic statement belongs here; a new DELETE target
// fails TestQueryPlanInventoryGatewayDeleteTargets until it is listed.
var planSmallTables = map[string]string{
	"quota_daily_usage_backfill": "one cursor row (id = 1) while the backfill runs, then empty",
}

var planBoundedIndexes = map[string]string{
	"idx_wallet_reservations_active": "WHERE status = 'active': in-flight wallet-session reservations only",
	"idx_quota_active_owner":         "WHERE status = 'active': in-flight quota reservations only",
	"idx_quota_active_expires":       "WHERE status = 'active': in-flight quota reservations only",
}

// planFinishedRows is the terminal lifecycle value of the status columns that
// partial indexes key on (see planFillAndAnalyze).
var planFinishedRows = map[string]map[string]any{
	"quota_reservations":          {"status": "settled"},
	"concurrency_reservations":    {"status": "released"},
	"wallet_session_reservations": {"status": "settled"},
	"video_jobs":                  {"status": "completed"},
}

func planInventoryGateway() []planCase {
	const glob = `'[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*Z'`
	return []planCase{
		// --- request path: auth and admission ---
		{name: "api key by hash", class: "hot", src: "store.go",
			sql:  `SELECT k.key_id, k.account_id, k.status, k.key_hash_prefix, k.created_at, a.status, a.quota_class, a.concurrency_class, a.privacy_required, m.allowed_models_json, m.default_trust_tier FROM api_keys k JOIN accounts a ON a.account_id = k.account_id LEFT JOIN api_key_allowed_models m ON m.key_id = k.key_id WHERE k.key_hash = ? LIMIT 1`,
			want: []string{"(key_hash=?)"}},
		{name: "api key reseller meta by id", class: "hot", src: "reseller.go",
			sql:  `SELECT key_kind, external_id, rpm_limit, concurrency_limit, ip_allowlist_json FROM api_keys WHERE key_id = ? LIMIT 1`,
			want: []string{"(key_id=?)"}},
		{name: "reseller keys paginated by kind", class: "hot",
			sql:  `SELECT k.key_id, k.key_hash_prefix, k.status, k.key_kind, k.external_id, k.rpm_limit, k.concurrency_limit, k.ip_allowlist_json, k.created_at, k.revoked_at, k.suspended_at, k.suspended_by, COALESCE(l.label, '') FROM api_keys k LEFT JOIN api_key_labels l ON l.key_id = k.key_id WHERE k.account_id = ? AND k.key_kind = ? AND k.key_id > ? ORDER BY k.key_id ASC LIMIT ?`,
			src:  "code",
			want: []string{"idx_api_keys_account_kind_key_id"}},
		{name: "reseller idempotency prune expired", class: "periodic", src: "reseller.go",
			sql:  `DELETE FROM reseller_idempotency_keys WHERE rowid IN (SELECT rowid FROM reseller_idempotency_keys WHERE expires_at > '' AND expires_at < ? LIMIT 100)`,
			want: []string{"idx_reseller_idempotency_expires"}},
		{name: "wallet session by bearer", class: "hot", src: "store.go",
			sql: `SELECT session_id, account_id, wallet_namespace, wallet_fingerprint, status, expires_at, total_token_cap, per_request_token_cap, model_allowlist_json, bearer_hash, bearer_key_id, verification_public_key, session_public_key, created_at, revoked_at, revoked_by, revoked_reason FROM wallet_sessions WHERE bearer_hash = ?`},
		{name: "daily usage used tokens", class: "hot", src: "store.go",
			sql: `SELECT CASE WHEN EXISTS (SELECT 1 FROM quota_daily_usage_backfill) THEN (SELECT COALESCE(SUM(total_tokens), 0) FROM usage_events WHERE account_id = ?1 AND window_date = ?2 AND NOT EXISTS ( SELECT 1 FROM quota_reservations qr WHERE qr.account_id = usage_events.account_id AND qr.request_id = usage_events.request_id AND qr.funding_source = 'allowance')) ELSE COALESCE((SELECT used_tokens FROM quota_daily_usage WHERE account_id = ?1 AND window_date = ?2), 0) END`},
		{name: "daily usage reserved tokens", class: "hot", src: "store.go",
			sql:  `SELECT COALESCE(SUM(reserved_tokens), 0) FROM quota_reservations WHERE account_id = ? AND window_date = ? AND status = 'active' AND funding_source = 'quota'`,
			want: []string{"account_id=? AND window_date=?"}},
		{name: "reap expired holds (account)", class: "hot", sql: reapExpiredQuotaHoldsAccountSQL,
			want: []string{"idx_quota_active_account_expires"}},
		{name: "refund expired wallet claims (account)", class: "hot", sql: refundExpiredWalletClaimsAccountSQL},
		{name: "refund expired wallet claim quota (account)", class: "hot", sql: refundExpiredWalletClaimQuotaAccountSQL,
			want: []string{"idx_quota_active_account_expires"}},
		{name: "refund expired wallet claim replays (account)", class: "hot", sql: refundExpiredWalletClaimReplaysAccountSQL},
		{name: "concurrency expire own", class: "hot", src: "store.go",
			sql:  `UPDATE concurrency_reservations SET status = 'expired', released_at = ? WHERE account_id = ? AND status = 'active' AND expires_at <= ?`,
			want: []string{"idx_concurrency_active_account"}},
		{name: "concurrency count", class: "hot", src: "store.go",
			sql:  `SELECT COUNT(*) FROM concurrency_reservations WHERE account_id = ? AND status = 'active' AND expires_at > ?`,
			want: []string{"idx_concurrency_active_account"}},
		{name: "usage event exists", class: "hot", src: "store.go",
			sql: `SELECT EXISTS(SELECT 1 FROM usage_events WHERE account_id = ? AND request_id = ?)`},
		{name: "concurrency release", class: "hot", src: "store.go",
			sql: `UPDATE concurrency_reservations SET status = 'released', released_at = ? WHERE account_id = ? AND request_id = ? AND status = 'active'`},
		{name: "quota settle", class: "hot", src: "store.go",
			sql: `UPDATE quota_reservations SET status = 'settled', settled_tokens = ?, settled_at = ?, effective_privacy_outcome = ?, settlement_hold = 0, funding_source = COALESCE(NULLIF(?, ''), funding_source) WHERE account_id = ? AND request_id = ?`},
		{name: "quota refund", class: "hot", src: "store.go",
			sql: `UPDATE quota_reservations SET status = 'refunded', settled_tokens = 0, settled_at = ?, settlement_hold = 0 WHERE account_id = ? AND request_id = ? AND created_at = ? AND status = 'active'`},
		{name: "settlement drain result", class: "hot", src: "settlement_fallback.go",
			sql: `UPDATE settlement_reconcile_attempts SET last_result = ?, next_attempt_after = '', operator_review = 0, operator_review_reason = '' WHERE account_id = ? AND request_id = ? AND reservation_created_at = ?`},
		// --- request path: wallet sessions and relay-blind replay ---
		{name: "metadata replay rate (session)", class: "hot", src: "store.go",
			srcText:   "`\n\t\t\tSELECT COUNT(*) FROM wallet_session_replays\n\t\t\tWHERE state = 'metadata_only' AND `+check.column+` = ? AND created_at >= ?`",
			srcValues: map[string]string{"check.column": "session_id"}, want: []string{"idx_wallet_replays_session_created"},
			// The three entries cover every column the rate check loops over.
			srcAlso: []string{`value string
	}{
		{column: "session_id", value: sessionID},
		{column: "account_id", value: accountID},
		{column: "metadata_client_ip", value: metadataClientIP},
	}
	for _, check := range checks {`}},
		{name: "metadata replay rate (account)", class: "hot", src: "store.go",
			srcText:   "`\n\t\t\tSELECT COUNT(*) FROM wallet_session_replays\n\t\t\tWHERE state = 'metadata_only' AND `+check.column+` = ? AND created_at >= ?`",
			srcValues: map[string]string{"check.column": "account_id"}, want: []string{"idx_wallet_replays_account_created"}},
		{name: "metadata replay rate (client ip)", class: "hot", src: "store.go",
			srcText:   "`\n\t\t\tSELECT COUNT(*) FROM wallet_session_replays\n\t\t\tWHERE state = 'metadata_only' AND `+check.column+` = ? AND created_at >= ?`",
			srcValues: map[string]string{"check.column": "metadata_client_ip"}, want: []string{"idx_wallet_replays_metadata_ip_created"}},
		{name: "wallet replay capacity", class: "hot", src: "store.go",
			sql: `SELECT COUNT(*), COALESCE(SUM(body_bytes), 0) FROM wallet_session_replays WHERE session_id = ?`},
		{name: "wallet session settled exposure", class: "hot", src: "store.go",
			sql: `SELECT COALESCE(SUM(settled_tokens), 0) FROM wallet_session_reservations WHERE session_id = ? AND status = 'settled'`},
		{name: "wallet session reserved exposure", class: "hot", src: "store.go",
			sql: `SELECT COALESCE(SUM(reserved_tokens), 0) FROM wallet_session_reservations WHERE session_id = ? AND status IN ('active', 'held', 'quarantined', 'stale_held')`},
		{name: "relay-blind replay seen", class: "hot", src: "store.go",
			sql: `SELECT 1 FROM relay_blind_replays WHERE account_id = ? AND wallet_session_id = ? AND ( request_id = ? OR request_replay_nonce_digest = ? OR buyer_ephemeral_public_key_digest = ? OR envelope_digest = ? ) LIMIT 1`},
		{name: "relay-blind replay retained", class: "hot", src: "store.go",
			sql: `SELECT retention_expires_at FROM relay_blind_replays WHERE account_id = ? AND wallet_session_id = ? AND (request_id = ? OR request_replay_nonce_digest = ? OR buyer_ephemeral_public_key_digest = ? OR envelope_digest = ?)`},
		{name: "relay-blind replay capacity", class: "hot", src: "store.go",
			sql: `SELECT COUNT(*), COALESCE(SUM(envelope_bytes), 0) FROM relay_blind_replays WHERE account_id = ? AND wallet_session_id = ?`},
		{name: "relay-blind replay expiry (inline on admission)", class: "hot", sql: deleteExpiredRelayBlindReplaysSQL,
			want: []string{"idx_relay_blind_replay_expires"}},

		// --- periodic: reservation sweeps ---
		{name: "expired hold probe", class: "periodic", sql: expiredActiveQuotaHoldExistsSQL, want: []string{"idx_quota_active_expires"}},
		{name: "reap expired holds (global)", class: "periodic", sql: reapExpiredQuotaHoldsGlobalSQL, want: []string{"idx_quota_active_expires"}},
		{name: "refund expired wallet claims (global)", class: "periodic", sql: refundExpiredWalletClaimsGlobalSQL,
			want: []string{"idx_wallet_reservations_active"}},
		{name: "refund expired wallet claim quota (global)", class: "periodic", sql: refundExpiredWalletClaimQuotaGlobalSQL,
			want: []string{"idx_quota_active_expires"}},
		{name: "refund expired wallet claim replays (global)", class: "periodic", sql: refundExpiredWalletClaimReplaysGlobalSQL,
			want: []string{"idx_wallet_replays_state"}},
		{name: "terminal quota window", class: "periodic", sql: terminalQuotaRetentionWindowSQL, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "terminal quota delete", class: "periodic", sql: deleteTerminalQuotaReservationsWindowSQL, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "stale wallet claim probe", class: "periodic", sql: staleWalletClaimProbeSQL, want: []string{"idx_wallet_replays_state"}},
		{name: "stale wallet claim refund", class: "periodic", sql: refundStaleWalletClaimsSQL, want: []string{"idx_wallet_reservations_active"}},
		{name: "stale wallet claim quota refund", class: "periodic", sql: refundStaleWalletClaimQuotaSQL, want: []string{"idx_wallet_replays_state"}},
		{name: "stale wallet claim replay refund", class: "periodic", src: "store.go",
			sql:  `UPDATE wallet_session_replays SET state = 'refunded', terminal_state = 'refunded', updated_at = ? WHERE state = 'claimed' AND updated_at < ? AND EXISTS ( SELECT 1 FROM wallet_session_reservations sr WHERE sr.session_id = wallet_session_replays.session_id AND sr.request_id = wallet_session_replays.request_id AND sr.status = 'refunded' AND sr.settled_at = ? )`,
			want: []string{"idx_wallet_replays_state"}},
		{name: "stale dispatch arms", class: "periodic", src: "store.go",
			sql: `SELECT sr.account_id, sr.session_id, sr.request_id FROM wallet_session_reservations sr JOIN wallet_session_replays r ON r.session_id = sr.session_id AND r.request_id = sr.request_id WHERE sr.status = 'active' AND r.state IN ('dispatch_armed', 'dispatched') AND r.updated_at < ? ORDER BY r.updated_at ASC`},
		{name: "dead peer probe", class: "periodic", src: "instance_ownership.go",
			sql:  `SELECT EXISTS ( SELECT 1 FROM quota_reservations WHERE status = 'active' AND owner_instance = ? AND settlement_hold = 0 AND NOT EXISTS ( SELECT 1 FROM wallet_session_reservations sr WHERE sr.account_id = quota_reservations.account_id AND sr.request_id = quota_reservations.request_id ) ) OR EXISTS (SELECT 1 FROM concurrency_reservations WHERE status = 'active' AND owner_instance = ?)`,
			want: []string{"idx_quota_active_owner", "idx_concurrency_active_owner"}},
		{name: "dead peer quota release", class: "periodic", src: "instance_ownership.go",
			sql:  `UPDATE quota_reservations SET status = 'expired', settled_tokens = 0, settled_at = ? WHERE status = 'active' AND settlement_hold = 0 AND owner_instance = ? AND NOT EXISTS ( SELECT 1 FROM wallet_session_reservations sr WHERE sr.account_id = quota_reservations.account_id AND sr.request_id = quota_reservations.request_id )`,
			want: []string{"idx_quota_active_owner"}},
		{name: "dead peer concurrency release", class: "periodic", src: "instance_ownership.go",
			sql:  `UPDATE concurrency_reservations SET status = 'expired', released_at = ? WHERE status = 'active' AND owner_instance = ?`,
			want: []string{"idx_concurrency_active_owner"}},
		// --- periodic: settlement reconciler and stale-hold age-out ---
		{name: "due settlement holds", class: "periodic", src: "store.go",
			srcText: "`\n\t\tSELECT qr.account_id, qr.request_id, COALESCE(wrm.session_id, ''), qr.window_date,\n\t\t\tqr.reserved_tokens, qr.expires_at, qr.created_at,\n\t\t\tqr.requested_privacy_mode, qr.effective_privacy_outcome, qr.relay_blind_envelope_digest,\n\t\t\tqr.relay_blind_key_record_digest, qr.relay_blind_kid, qr.relay_blind_provider_binding_digest,\n\t\t\tqr.input_token_upper_bound, qr.max_output_tokens,\n\t\t\tqr.relay_blind_settlement_mode, qr.relay_blind_internal_request_id\n\t\tFROM quota_reservations qr\n\t\tLEFT JOIN wallet_session_request_map wrm\n\t\t\tON wrm.account_id = qr.account_id AND wrm.request_id = qr.request_id\n\t\tLEFT JOIN settlement_reconcile_attempts sra\n\t\t\tON sra.account_id = qr.account_id AND sra.request_id = qr.request_id AND sra.reservation_created_at = qr.created_at\n\t\tWHERE qr.status = 'active' AND qr.settlement_hold = 1\n\t\t\tAND COALESCE(sra.operator_review, 0) = 0\n\t\t\tAND `+settlementHoldDuePredicate+`\n\t\tORDER BY COALESCE(sra.attempt_sequence, 0) ASC, qr.expires_at ASC, qr.created_at ASC\n\t\tLIMIT ?`"},
		{name: "settlement hold review backlog", class: "periodic", src: "store.go",
			sql: `SELECT COUNT(*), COALESCE(MIN(qr.created_at), '') FROM quota_reservations qr JOIN settlement_reconcile_attempts sra ON sra.account_id = qr.account_id AND sra.request_id = qr.request_id AND sra.reservation_created_at = qr.created_at WHERE qr.status = 'active' AND qr.settlement_hold = 1 AND sra.operator_review = 1`,
			// Searches operator_review = 1 only: the operator review set.
			allowScan: []string{"sra"}},
		{name: "stale settlement hold candidates", class: "periodic", src: "settlement_stale_hold.go",
			srcText: "`\n\t\tSELECT qr.account_id, qr.request_id, '', qr.window_date,\n\t\t\tqr.reserved_tokens, qr.expires_at, qr.created_at,\n\t\t\tqr.requested_privacy_mode, qr.effective_privacy_outcome, qr.relay_blind_envelope_digest,\n\t\t\tqr.relay_blind_key_record_digest, qr.relay_blind_kid, qr.relay_blind_provider_binding_digest,\n\t\t\tqr.input_token_upper_bound, qr.max_output_tokens,\n\t\t\tqr.relay_blind_settlement_mode, qr.relay_blind_internal_request_id\n\t\tFROM quota_reservations qr\n\t\tJOIN settlement_reconcile_attempts sra\n\t\t\tON sra.account_id = qr.account_id AND sra.request_id = qr.request_id\n\t\t\t\tAND sra.reservation_created_at = qr.created_at\n\t\tWHERE `+staleSettlementHoldEligibleSQL+`\n\t\t\tAND (? = 1 OR julianday(qr.expires_at) > julianday(?)\n\t\t\t\tOR (julianday(qr.expires_at) = julianday(?) AND (qr.account_id, qr.request_id) > (?, ?)))\n\t\tORDER BY julianday(qr.expires_at) ASC, qr.account_id ASC, qr.request_id ASC\n\t\tLIMIT ?`",
			// Searches operator_review = 1 only: the operator review set.
			allowScan: []string{"sra"}},
		// --- periodic: table retention (decision log Entry 77A) ---
		{name: "usage retention batch", class: "periodic", sql: selectUsageRetentionBatchSQL, want: []string{"idx_usage_created_at"}},
		{name: "usage retention dry-run count", class: "periodic", sql: countUsageRetentionBatchSQL, want: []string{"idx_usage_created_at"}},
		{name: "usage retention delete", class: "periodic", src: "retention.go",
			srcText: "`DELETE FROM usage_events WHERE rowid IN (`+placeholders(len(rowids))+`)`", want: []string{"INTEGER PRIMARY KEY"}},
		{name: "usage rollup upsert", class: "periodic", sql: upsertUsageDailyRollupSQL},
		{name: "usage oldest row", class: "periodic", src: "retention.go",
			sql:  `SELECT COALESCE(MIN(created_at), '') FROM usage_events WHERE created_at GLOB ` + glob,
			want: []string{"idx_usage_created_at"}},
		{name: "concurrency retention window", class: "periodic", sql: concurrencyRetentionWindowSQL, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "concurrency retention delete", class: "periodic", src: "code", sql: deleteConcurrencyRetentionWindowSQL, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "concurrency retention dry-run count", class: "periodic", src: "code", sql: countConcurrencyRetentionWindowSQL, want: []string{"INTEGER PRIMARY KEY"}},
		{name: "concurrency oldest row", class: "periodic", src: "retention.go",
			sql: `SELECT COALESCE((SELECT created_at FROM concurrency_reservations ORDER BY rowid LIMIT 1), '')`,
			// Reads the first row in rowid order and stops (LIMIT 1).
			allowScan: []string{"concurrency_reservations"}},
		{name: "quota daily usage backfill batch", class: "periodic", sql: quotaDailyUsageBackfillBatchSQL, want: []string{"INTEGER PRIMARY KEY"}},
		// --- periodic: event-table prunes ---
		{name: "demand prune", class: "periodic", sql: pruneDemandEventsBatchSQL, want: []string{"idx_demand_created_model"}},
		{name: "pass telemetry prune", class: "periodic", src: "pass_telemetry.go",
			sql:  `DELETE FROM pass_client_telemetry WHERE id IN (SELECT id FROM pass_client_telemetry WHERE ts_ms < ? ORDER BY ts_ms ASC LIMIT ?)`,
			want: []string{"idx_pass_client_telemetry_ts"}},
		{name: "pass telemetry window accounts", class: "periodic", src: "pass_telemetry.go",
			sql:  `SELECT account_id FROM pass_client_telemetry WHERE ts_ms>=? AND ts_ms<=? GROUP BY account_id ORDER BY MAX(ts_ms) DESC LIMIT ?`,
			want: []string{"idx_pass_client_telemetry_ts"}},
		{name: "swarm usage prune", class: "periodic", src: "swarm_usage.go",
			sql:  `DELETE FROM swarm_usage_events WHERE rowid IN ( SELECT rowid FROM swarm_usage_events WHERE created_at < ? ORDER BY created_at ASC LIMIT ? )`,
			want: []string{"idx_swarm_usage_created_at"}},
		{name: "video jobs prune", class: "periodic", src: "video_jobs.go",
			sql:  `DELETE FROM video_jobs WHERE job_id IN (SELECT job_id FROM video_jobs WHERE status NOT IN ('queued','in_progress') AND updated_at < ? ORDER BY updated_at LIMIT ?)`,
			want: []string{"idx_video_jobs_terminal_updated"}},
		{name: "video jobs due", class: "periodic", src: "video_jobs.go",
			sql:  `SELECT EXISTS(SELECT 1 FROM video_jobs WHERE status IN ('queued','in_progress') AND next_poll_at <= ?)`,
			want: []string{"idx_video_jobs_open"}},
		{name: "video jobs claim", class: "periodic", src: "video_jobs.go",
			sql:  `SELECT job_id FROM video_jobs WHERE status IN ('queued','in_progress') AND next_poll_at <= ? AND (lease_until <= ? OR lease_owner = ?) ORDER BY next_poll_at LIMIT ?`,
			want: []string{"idx_video_jobs_open"}},
		{name: "oauth handoffs prune", class: "periodic", src: "store.go",
			sql: `DELETE FROM oauth_handoffs WHERE expires_at <= ?`, want: []string{"idx_oauth_handoffs_expires"}},
		{name: "oauth states prune", class: "periodic", src: "store.go",
			sql: `DELETE FROM oauth_states WHERE expires_at <= ?`, want: []string{"idx_oauth_states_expires"}},
		{name: "device authorizations prune", class: "periodic", src: "device_auth.go",
			sql: `DELETE FROM device_authorizations WHERE expires_at <= ?`, want: []string{"idx_device_authorizations_expires"}},
		{name: "email auth codes prune", class: "periodic", src: "verified_auth.go",
			sql: `DELETE FROM email_auth_codes WHERE expires_at <= ?`, want: []string{"idx_email_auth_codes_expires"}},
		{name: "apple nonces prune", class: "periodic", src: "verified_auth.go",
			sql: `DELETE FROM apple_auth_nonces WHERE expires_at <= ?`, want: []string{"idx_apple_auth_nonces_expires"}},
		{name: "wallet auth challenges prune walk", class: "periodic", src: "wallet_login.go",
			sql: `SELECT nonce_hash, expires_at FROM wallet_auth_challenges ORDER BY expires_at ASC LIMIT 1000`, want: []string{"idx_wallet_auth_challenges_expires"},
			// Walks idx_wallet_auth_challenges_expires from the oldest row and
			// stops after LIMIT 1000.
			allowScan: []string{"wallet_auth_challenges"}},
		{name: "app attest challenges prune", class: "periodic", src: "app_attest.go",
			sql: `DELETE FROM app_attest_challenges WHERE expires_at <= ?`, want: []string{"idx_app_attest_challenges_expires"}},
		{name: "app free counts prune", class: "periodic", src: "app_attest.go",
			sql: `DELETE FROM app_free_counts WHERE day < ?`},
		{name: "app attest devices prune select", class: "periodic", src: "app_attest.go",
			sql: `SELECT guest_key_id FROM app_attest_devices WHERE last_used_at < ? AND guest_key_id != '' AND blocked = 0`, want: []string{"idx_app_attest_devices_last_used"}},
		{name: "app attest devices prune", class: "periodic", src: "app_attest.go",
			sql: `DELETE FROM app_attest_devices WHERE last_used_at < ? AND blocked = 0`, want: []string{"idx_app_attest_devices_last_used"}},
		{name: "email notification log prune", class: "periodic", src: "email_notifications.go",
			sql: `DELETE FROM email_notification_log WHERE day_utc < ?`, want: []string{"idx_email_notification_log_day"}},
		{name: "sign-in hold probe", class: "periodic", src: "account_deletion_self.go",
			sql: `SELECT EXISTS (SELECT 1 FROM deleted_sign_in_holds WHERE expires_at <= ?1) OR EXISTS (SELECT 1 FROM sign_in_hold_accounts WHERE expires_at <= ?1)`},
		{name: "sign-in hold expire accounts", class: "periodic", src: "account_deletion_self.go",
			sql: `DELETE FROM sign_in_hold_accounts WHERE expires_at <= ?`},
		{name: "sign-in hold expire deleted", class: "periodic", src: "account_deletion_self.go",
			sql: `DELETE FROM deleted_sign_in_holds WHERE expires_at <= ?`},
		{name: "issuance window prune", class: "hot", src: "instant_signup.go",
			sql: `DELETE FROM public_issuance_events WHERE surface = ? AND created_at < ?`, want: []string{"(surface=? AND created_at<?)"}},
		{name: "issuance window prune (batched)", class: "hot", src: "store.go",
			sql: `DELETE FROM public_issuance_events WHERE rowid IN ( SELECT rowid FROM public_issuance_events WHERE surface = ? AND created_at < ? LIMIT 100 )`, want: []string{"(surface=? AND created_at<?)"}},
		{name: "issuance first reservation", class: "hot", src: "store.go",
			sql: `SELECT MIN(created_at) FROM public_issuance_events WHERE surface = ? AND client_ip = ?`, want: []string{"(surface=? AND client_ip=?)"}},
		{name: "legacy signup count", class: "hot", src: "store.go",
			sql: `SELECT COUNT(*) FROM signup_events WHERE provider = 'github' AND client_ip = ? AND created_at >= ?`, want: []string{"idx_signup_ip_created (client_ip=? AND created_at>?)"}},
		{name: "legacy signup count (shared)", class: "hot", src: "store.go",
			sql: `SELECT COUNT(*) FROM signup_events WHERE provider NOT IN ('github', 'google', 'apple', 'email', 'evm', 'solana', 'instant_email') AND client_ip = ? AND created_at >= ?`, want: []string{"idx_signup_ip_created (client_ip=? AND created_at>?)"}},
		{name: "legacy demo session count", class: "hot", src: "store.go",
			sql: `SELECT COUNT(*) FROM demo_session_events WHERE client_ip = ? AND created_at >= ?`, want: []string{"idx_demo_session_ip_created (client_ip=? AND created_at>?)"}},
		// The legacy-window variant appends an upper bound to each count.
		{name: "legacy signup count (bounded)", class: "hot", src: "store.go",
			sql: `SELECT COUNT(*) FROM signup_events WHERE provider = 'github' AND client_ip = ? AND created_at >= ?`, appendSQL: ` AND created_at < ?`,
			srcAlso: []string{"default:\n\t\treturn 0, nil\n\t}\n\targs := []any{clientIP, windowStart}\n\tif legacyUpperBound != \"\" {\n\t\tquery += ` AND created_at < ?`\n\t\targs = append(args, legacyUpperBound)\n\t}\n\tvar count int"}, want: []string{"idx_signup_ip_created (client_ip=? AND created_at>? AND created_at<?)"}},
		{name: "demo session count (bounded)", class: "hot", src: "store.go",
			sql: `SELECT COUNT(*) FROM demo_session_events WHERE client_ip = ? AND created_at >= ?`, appendSQL: ` AND created_at < ?`,
			srcAlso: []string{"default:\n\t\treturn 0, nil\n\t}\n\targs := []any{clientIP, windowStart}\n\tif legacyUpperBound != \"\" {\n\t\tquery += ` AND created_at < ?`\n\t\targs = append(args, legacyUpperBound)\n\t}\n\tvar count int"}, want: []string{"idx_demo_session_ip_created (client_ip=? AND created_at>? AND created_at<?)"}},
		{name: "issuance window count", class: "hot", src: "instant_signup.go",
			sql:  `SELECT COUNT(*) FROM public_issuance_events WHERE surface = ? AND client_ip = ? AND created_at >= ?`,
			want: []string{"idx_public_issuance_surface_ip_created"}},
		{name: "issuance release", class: "hot", src: "instant_signup.go",
			sql: `DELETE FROM public_issuance_events WHERE rowid = ( SELECT rowid FROM public_issuance_events WHERE surface = ? AND client_ip = ? AND created_at = ? LIMIT 1)`},
		{name: "payment email claim release", class: "periodic", src: "email_notifications.go",
			sql: `DELETE FROM payment_email_log WHERE event_id = ? AND template = ? AND status = 'claimed' AND provider_message_id = ''`},
		{name: "wallet auth challenge delete", class: "periodic", src: "wallet_login.go",
			sql: `DELETE FROM wallet_auth_challenges WHERE nonce_hash = ?`},
		{name: "allowance active days note", class: "hot", src: "allowance_funding.go",
			sql: `DELETE FROM allowance_active_days WHERE account_id = ? AND day = ?`},
		{name: "allowance active days prune", class: "hot", src: "allowance_funding.go",
			sql: `DELETE FROM allowance_active_days WHERE day < ?`, want: []string{"idx_allowance_active_days_day"}},
		// --- support diagnostics: strictly single-account indexed snapshot ---
		{name: "support diag account", class: "hot", sql: supportDiagAccountSQL,
			want: []string{"(account_id=?)"}},
		{name: "support diag tokens today", class: "hot", sql: supportDiagTokensTodaySQL,
			want: []string{"idx_usage_account_date"}},
		{name: "support diag tokens 24h", class: "hot", sql: supportDiagTokens24hSQL,
			want: []string{"idx_usage_account_date"}},
		{name: "support diag active reserved", class: "hot", sql: supportDiagActiveReservedSQL,
			want: []string{"idx_quota_active_account_expires"}},
		{name: "support diag api keys", class: "hot", src: "explorer.go",
			sql:  `SELECT key_id, key_hash_prefix, status, created_at, revoked_at FROM api_keys WHERE account_id = ? ORDER BY created_at DESC, key_id DESC`,
			want: []string{"idx_api_keys_account"}},
		{name: "support diag recent requests", class: "hot", sql: supportDiagRecentRequestsSQL,
			want: []string{"idx_usage_account_date"}},
	}
}

func TestQueryPlanInventoryGateway(t *testing.T) {
	cases := planResolve(t, planInventoryGateway())
	assertPlanSources(t, cases)
	store := newTestStore(t)
	dbs := map[string]*sql.DB{"": store.db}
	var stats int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_stat1'`).Scan(&stats); err != nil {
		t.Fatal(err)
	}
	if stats != 0 {
		t.Fatal("fixture must start without sqlite_stat1 (production has none)")
	}
	runPlanInventory(t, "no-stats", dbs, cases)
	planFillAndAnalyze(t, store.db, 1000, planFinishedRows)
	runPlanInventory(t, "analyzed", dbs, cases)
}

// planGatewayDeleteAllow lists DELETE targets with no inventory entry, each
// with why its plan cannot grow with traffic.
var planGatewayDeleteAllow = map[string]string{
	// Account erasure and support-ticket cleanup: rare admin/user actions,
	// each keyed by account_id or ticket_id (account_deletion*.go,
	// support_tickets.go).
	"account_content_hash_keys": "account erasure by account_id (primary key)",
	"account_deletion_tickets":  "deletion tickets: account erasure and expired tickets of one account",
	"account_identities":        "account erasure by account_id",
	"api_key_labels":            "account erasure by the account's key ids",
	"email_notification_prefs":  "account erasure by account_id",
	"support_ticket_drafts":     "ticket cleanup by ticket id",
	"support_ticket_messages":   "ticket cleanup by ticket id",
	"support_tickets":           "ticket cleanup by account_id / ticket id",
	"wallet_session_challenges": "account erasure by account_id",
	// One-off migrations.
	"api_key_allowed_models":     "one-time mirror invalidation in a schema migration; otherwise by key_id",
	"quota_daily_usage":          "trigger body deletes one (account_id, window_date) primary-key row; a reset clears it once in a migration",
	"quota_daily_usage_backfill": "one cursor row",
}

func TestQueryPlanInventoryGatewayDeleteTargets(t *testing.T) {
	assertDeleteTargetsCovered(t, planResolve(t, planInventoryGateway()), planGatewayDeleteAllow)
}

// TestQueryPlanInventoryGatewayWrites plans every UPDATE/DELETE statement
// of this package, without statistics and after ANALYZE.
func TestQueryPlanInventoryGatewayWrites(t *testing.T) {
	store := newTestStore(t)
	stats := newTestStore(t)
	planFillAndAnalyze(t, stats.db, 1000, planFinishedRows)
	assertWritesPlanned(t, []string{"."}, []*sql.DB{store.db}, []*sql.DB{stats.db},
		planResolve(t, planInventoryGateway()), planGatewayWriteAllow, planGatewayDynamicWriteAllow)
}

// planLowCardinalityColumns are flag columns: an index search constrained
// by these alone walks most of the table (planWeakSearch).
var planLowCardinalityColumns = map[string]bool{
	"settlement_hold": true,
	"operator_review": true,
	"blocked":         true,
}

// planSrcValues gives the SQL of the Go values joined into srcText
// statements (planResolve).
var planSrcValues = map[string]string{
	"settlementHoldDuePredicate":     settlementHoldDuePredicate,
	"staleSettlementHoldEligibleSQL": staleSettlementHoldEligibleSQL,
	"placeholders(len(rowids))":      "?, ?, ?",
}

// planGatewayWriteAllow lists UPDATE/DELETE statements that may scan, keyed
// by planWriteKey (file, opening text and a hash of the statement).
var planGatewayWriteAllow = map[string]string{
	"instant_signup.go: UPDATE accounts SET quota_class = 'prepaid' WHERE LOWER(quot #ac4a078e": "one-time migration (runtime_config marker)",
	"wallet_login.go: UPDATE accounts SET quota_class = 'prepaid' WHERE quota_clas #88cce168":   "one-time migration (runtime_config marker)",
	// Account deletion (operator or owner, rare); the tables below are
	// short-lived and pruned, or small.
	"account_deletion.go: DELETE FROM device_authorizations WHERE account_id = ? #c890cdd7":            "account deletion; expiring rows, pruned",
	"account_deletion.go: DELETE FROM oauth_handoffs WHERE account_id = ? #fa57779c":                   "account deletion; expiring rows, pruned",
	"account_deletion.go: DELETE FROM wallet_auth_challenges WHERE EXISTS (SELECT 1 FR #a70694c0":      "account deletion; expiring rows, pruned",
	"account_deletion.go: UPDATE app_attest_devices SET linked_account_id = '', linked #3bff6e0a":      "account deletion",
	"account_deletion.go: UPDATE payment_email_log SET provider_message_id = '' WHERE  #b3291eaa":      "account deletion",
	"account_deletion_self.go: DELETE FROM account_deletion_tickets WHERE expires_at <= ? O #875a628c": "few short-lived tickets",
	// TODO(#355 follow-up: app attest link index): linking a device clears
	// the key's other devices by linked_key_id, whose index is partial
	// (linked_key_id != ''), so "= ?" cannot use it. App attest is off by
	// default; add "AND linked_key_id != ''" when it is turned on.
	"app_attest.go: UPDATE app_attest_devices SET linked_account_id = '', linked #c13c8675": "app attest device link; follow-up",
}

// planGatewayDynamicWriteAllow lists UPDATE/DELETE statements assembled at
// run time, each with the reason its write is bounded.
var planGatewayDynamicWriteAllow = map[string]string{
	"email_notifications.go: ` UPDATE account_identities SET provider_email_verified = 1  #4381c419": "one GitHub identity, by (provider, provider_user_id)",
	"support_tickets.go: `DELETE FROM support_ticket_drafts WHERE ticket_id IN (` + i #c2720a12":     "by ticket id list",
	"support_tickets.go: `DELETE FROM support_ticket_messages WHERE ticket_id IN (` + #c1b45916":     "by ticket id list",
	"support_tickets.go: `DELETE FROM support_tickets WHERE account_id = '' AND ticke #6d45e050":     "by ticket id list (visitor tickets)",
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
