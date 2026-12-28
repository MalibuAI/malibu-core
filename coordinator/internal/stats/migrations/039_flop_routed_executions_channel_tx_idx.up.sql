-- SPEC-055 v0.1.2: Non-breaking index-only migration (safe before or after Coordinator rollout).
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx ON flop_routed_executions (flop_channel_id, flop_settle_tx) WHERE flop_channel_id != '' AND flop_settle_tx != '';
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_verified_pubkey ON flop_routed_executions (pubkey_hex) INCLUDE (flop_gn) WHERE bridge_proof_verified = TRUE;
