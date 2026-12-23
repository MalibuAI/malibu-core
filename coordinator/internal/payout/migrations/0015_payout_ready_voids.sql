-- SPEC-016 §4.6a — audit record of ledger_payout_ready rows an operator
-- voided before any transfer attempt. One row per voided payout; the
-- idempotency key identifies the request that voided it. Append-only.
CREATE TABLE IF NOT EXISTS payout_ready_voids (
    payout_id            INTEGER PRIMARY KEY,
    provider_id          TEXT NOT NULL,
    provider_credits     INTEGER NOT NULL,
    gross_credits        INTEGER NOT NULL,
    source_credit_count  INTEGER NOT NULL,
    -- SPEC-005 §7.10: what the void did to the source credits.
    released_credit_count      INTEGER NOT NULL,
    released_provider_credits  INTEGER NOT NULL,
    withheld_credit_count      INTEGER NOT NULL,
    withheld_provider_credits  INTEGER NOT NULL,
    integrity_held_credit_count      INTEGER NOT NULL,
    integrity_held_provider_credits  INTEGER NOT NULL,
    window_start_utc     TEXT NOT NULL,
    window_end_utc       TEXT NOT NULL,
    reason               TEXT NOT NULL CHECK(length(reason) BETWEEN 1 AND 500),
    actor                TEXT NOT NULL,
    idempotency_key      TEXT NOT NULL UNIQUE,
    voided_at_utc        TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS trg_payout_ready_voids_no_update
BEFORE UPDATE ON payout_ready_voids BEGIN SELECT RAISE(ABORT, 'payout_ready_voids is append-only'); END;
CREATE TRIGGER IF NOT EXISTS trg_payout_ready_voids_no_delete
BEFORE DELETE ON payout_ready_voids BEGIN SELECT RAISE(ABORT, 'payout_ready_voids is append-only'); END;
