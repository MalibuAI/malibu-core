-- SPEC-055 v0.1.2: statsmigrations.Apply runs inside BeginTx (CONCURRENTLY forbidden); table has 0 prod rows while SPEC-055 is not-deployed.
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_channel_settle_tx ON flop_routed_executions (flop_channel_id, flop_settle_tx);
CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_verified_pubkey ON flop_routed_executions (pubkey_hex) INCLUDE (flop_gn) WHERE bridge_proof_verified = TRUE;
