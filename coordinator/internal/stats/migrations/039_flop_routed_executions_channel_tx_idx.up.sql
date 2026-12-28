-- SPEC-055 v0.1.2: Enforce database-level uniqueness and O(log n) lookup for
-- non-empty settled FLOP compute-channel turns on flop_routed_executions.
-- Any historical duplicate (flop_channel_id, flop_settle_tx) keeps the row
-- referenced by flop_points_ledger (or paid_usdc_credits > 0, then earliest id)
-- and never deletes a ledger-referenced execution row.
WITH ranked AS (
    SELECT e.id,
           ROW_NUMBER() OVER (
               PARTITION BY e.flop_channel_id, e.flop_settle_tx
               ORDER BY EXISTS (
                   SELECT 1 FROM flop_points_ledger l
                    WHERE l.source_ref = 'routed:' || e.request_id
               ) DESC,
               (e.paid_usdc_credits > 0) DESC,
               e.id ASC
           ) AS rn
      FROM flop_routed_executions e
     WHERE e.flop_channel_id != '' AND e.flop_settle_tx != ''
)
DELETE FROM flop_routed_executions d
 USING ranked r
 WHERE d.id = r.id
   AND r.rn > 1
   AND NOT EXISTS (
       SELECT 1 FROM flop_points_ledger l
        WHERE l.source_ref = 'routed:' || d.request_id
   );

CREATE UNIQUE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx
    ON flop_routed_executions (flop_channel_id, flop_settle_tx)
    WHERE flop_channel_id != '' AND flop_settle_tx != '';
