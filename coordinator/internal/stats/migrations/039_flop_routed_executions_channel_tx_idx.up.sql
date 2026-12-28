-- SPEC-055 v0.1.2: Enforce database-level uniqueness and O(log n) lookup for
-- non-empty settled FLOP compute-channel turns on flop_routed_executions.
-- Migration 036 defines flop_routed_executions.funding as unconstrained
-- TEXT NOT NULL DEFAULT '' and grants SELECT, INSERT, UPDATE, DELETE on
-- flop_routed_executions to flop_campaign_writer (flop_points_ledger remains
-- strictly append-only).
DELETE FROM flop_routed_executions a
 USING flop_routed_executions b
 WHERE a.id > b.id
   AND a.flop_channel_id != ''
   AND a.flop_settle_tx != ''
   AND a.flop_channel_id = b.flop_channel_id
   AND a.flop_settle_tx = b.flop_settle_tx;

CREATE UNIQUE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx
    ON flop_routed_executions (flop_channel_id, flop_settle_tx)
    WHERE flop_channel_id != '' AND flop_settle_tx != '';
