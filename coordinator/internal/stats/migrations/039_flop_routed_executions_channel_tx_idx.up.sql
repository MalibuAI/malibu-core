-- SPEC-055 v0.1.2: Partial index on (flop_channel_id, flop_settle_tx) + dedicated per-miner commit sequence.
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx
    ON flop_routed_executions (flop_channel_id, flop_settle_tx)
    WHERE flop_channel_id != '' AND flop_settle_tx != '';

CREATE SEQUENCE IF NOT EXISTS flop_miner_routed_commit_seq;
REVOKE ALL ON SEQUENCE flop_miner_routed_commit_seq
    FROM PUBLIC, rewards_writer, stats_rollup, provider_portal, stats_reader;
GRANT USAGE, SELECT ON SEQUENCE flop_miner_routed_commit_seq TO flop_campaign_writer;
