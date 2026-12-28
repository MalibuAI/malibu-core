-- SPEC-055 v0.1.2: Replay/verified indexes + per-miner commit sequence table.
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx ON flop_routed_executions (flop_channel_id, flop_settle_tx) WHERE flop_channel_id != '' AND flop_settle_tx != '';
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_verified_pubkey ON flop_routed_executions (pubkey_hex) INCLUDE (flop_gn) WHERE bridge_proof_verified = TRUE;
CREATE TABLE IF NOT EXISTS flop_miner_commit_seq (pubkey_hex TEXT PRIMARY KEY CHECK (length(pubkey_hex) = 64), commit_seq BIGINT NOT NULL CHECK (commit_seq >= 0));
REVOKE ALL ON flop_miner_commit_seq FROM PUBLIC, rewards_writer, stats_rollup, provider_portal, stats_reader;
GRANT SELECT, INSERT, UPDATE, DELETE ON flop_miner_commit_seq TO flop_campaign_writer;
