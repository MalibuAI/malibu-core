-- SPEC-055 v0.1.2: Non-destructive partial B-tree index on non-empty
-- (flop_channel_id, flop_settle_tx) turns for O(log n) replay/upgrade lookup
-- under PGStore's flop_ch transaction-scoped advisory lock (zero rows mutated).
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx
    ON flop_routed_executions (flop_channel_id, flop_settle_tx)
    WHERE flop_channel_id != '' AND flop_settle_tx != '';
