-- SPEC-055-R004: a miner claim's audit event no longer holds the display handle,
-- because flop_campaign_writer may only add to this table and a closed account's
-- handle has to go. This removes it from the events written before.
UPDATE flop_campaign_audit_events
   SET detail_json = detail_json - 'display_handle'
 WHERE event_type = 'miner_claimed' AND detail_json ? 'display_handle';
