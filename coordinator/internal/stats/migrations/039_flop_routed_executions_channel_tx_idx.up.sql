-- SPEC-055 v0.1.2: Archive any historical duplicate (flop_channel_id, flop_settle_tx)
-- rows before building idx_flop_routed_executions_channel_settle_tx; extra paid or
-- ledger-referenced rows clear (flop_channel_id, flop_settle_tx) in place so zero
-- accounting history is lost and CREATE UNIQUE INDEX never aborts.
CREATE TABLE IF NOT EXISTS flop_routed_executions_dedup_archive (
    LIKE flop_routed_executions INCLUDING DEFAULTS,
    archived_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    archive_action TEXT NOT NULL
);

REVOKE ALL ON flop_routed_executions_dedup_archive
    FROM PUBLIC, rewards_writer, stats_rollup, provider_portal, stats_reader;
GRANT SELECT, INSERT ON flop_routed_executions_dedup_archive TO flop_campaign_writer;

WITH ranked AS (
    SELECT e.id,
           (e.paid_usdc_credits > 0 OR EXISTS (
               SELECT 1 FROM flop_points_ledger l
                WHERE l.source_ref = 'routed:' || e.request_id
           )) AS has_accounting,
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
),
archived AS (
    INSERT INTO flop_routed_executions_dedup_archive
    SELECT e.*, now(),
           CASE WHEN r.has_accounting THEN 'cleared_duplicate_channel_tx' ELSE 'deleted_unbilled_duplicate' END
      FROM flop_routed_executions e
      JOIN ranked r ON r.id = e.id
     WHERE r.rn > 1
    RETURNING id
),
cleared AS (
    UPDATE flop_routed_executions u
       SET flop_channel_id = '',
           flop_settle_tx = ''
      FROM ranked r
     WHERE u.id = r.id
       AND r.rn > 1
       AND r.has_accounting
    RETURNING u.id
)
DELETE FROM flop_routed_executions d
 USING ranked r
 WHERE d.id = r.id
   AND r.rn > 1
   AND NOT r.has_accounting;

CREATE UNIQUE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx
    ON flop_routed_executions (flop_channel_id, flop_settle_tx)
    WHERE flop_channel_id != '' AND flop_settle_tx != '';
