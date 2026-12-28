-- SPEC-055 v0.1.2: Partial B-tree index on non-empty (flop_channel_id, flop_settle_tx).
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx
    ON flop_routed_executions (flop_channel_id, flop_settle_tx)
    WHERE flop_channel_id != '' AND flop_settle_tx != '';
