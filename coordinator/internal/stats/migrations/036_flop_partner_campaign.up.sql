-- SPEC-055 v0.1.0 — Isolated FLOP Pioneer Leaderboard & Partner Campaign Ledger.
--
-- Completely isolated from SPEC-021 (MALIBU emission), SPEC-022 (verified model
-- settlement), and Season 1 Genesis (genesis_season1_slots). Dedicated role
-- `flop_campaign_writer` owns writes; `stats_reader` receives SELECT ONLY on
-- the precomputed public projection `flop_leaderboard_current`.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'flop_campaign_writer') THEN
        CREATE ROLE flop_campaign_writer NOLOGIN;
    END IF;
END
$$;

CREATE TABLE IF NOT EXISTS flop_miners_current (
    pubkey_hex          TEXT PRIMARY KEY CHECK (length(pubkey_hex) = 64),
    ss58_address        TEXT NOT NULL,
    handle              TEXT NOT NULL DEFAULT '',
    model               TEXT NOT NULL DEFAULT '',
    ip_group_id         TEXT NOT NULL DEFAULT '',
    org_cluster_id      TEXT NOT NULL DEFAULT '',
    behind_cdn          BOOLEAN NOT NULL DEFAULT FALSE,
    opt_out             BOOLEAN NOT NULL DEFAULT FALSE,
    wash_status         TEXT NOT NULL DEFAULT 'clean' CHECK (wash_status IN ('clean', 'flagged', 'excluded')),
    ready_24h           DOUBLE PRECISION NOT NULL DEFAULT 0,
    live_7d             DOUBLE PRECISION NOT NULL DEFAULT 0,
    settled_count       BIGINT NOT NULL DEFAULT 0,
    timeouts_count      BIGINT NOT NULL DEFAULT 0,
    gn_total            DOUBLE PRECISION NOT NULL DEFAULT 0,
    paid_flop           DOUBLE PRECISION NOT NULL DEFAULT 0,
    cap_gflops_per_sec  DOUBLE PRECISION NOT NULL DEFAULT 0,
    total_stake_flop    DOUBLE PRECISION NOT NULL DEFAULT 0,
    canary_status       TEXT NOT NULL DEFAULT 'unknown',
    snapshot_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_flop_miners_current_cluster
    ON flop_miners_current (org_cluster_id);
CREATE INDEX IF NOT EXISTS idx_flop_miners_current_ip_group
    ON flop_miners_current (ip_group_id);

CREATE TABLE IF NOT EXISTS flop_miner_daily_snapshots (
    pubkey_hex           TEXT NOT NULL CHECK (length(pubkey_hex) = 64),
    epoch_day            DATE NOT NULL,
    poll_count           INT NOT NULL DEFAULT 0,
    ready_poll_count     INT NOT NULL DEFAULT 0,
    canary_passed_count  INT NOT NULL DEFAULT 0,
    settled_delta        BIGINT NOT NULL DEFAULT 0,
    timeouts_delta       BIGINT NOT NULL DEFAULT 0,
    gn_delta             DOUBLE PRECISION NOT NULL DEFAULT 0,
    paid_planck_delta    BIGINT NOT NULL DEFAULT 0,
    anomaly_flags        JSONB NOT NULL DEFAULT '[]'::jsonb,
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (pubkey_hex, epoch_day)
);

CREATE TABLE IF NOT EXISTS flop_points_ledger (
    id               BIGSERIAL PRIMARY KEY,
    pubkey_hex       TEXT NOT NULL CHECK (length(pubkey_hex) = 64),
    epoch_day        DATE NOT NULL,
    track            TEXT NOT NULL CHECK (track IN ('passive_pioneer', 'active_malibu_routed', 'active_verified_spec022')),
    points_micro     BIGINT NOT NULL,
    idempotency_key  TEXT NOT NULL UNIQUE CHECK (length(idempotency_key) BETWEEN 1 AND 256),
    source_ref       TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL CHECK (status IN ('unclaimed', 'claimed', 'forfeited', 'opted_out')),
    policy_version   TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_flop_points_ledger_pubkey_day
    ON flop_points_ledger (pubkey_hex, epoch_day);
CREATE INDEX IF NOT EXISTS idx_flop_points_ledger_status
    ON flop_points_ledger (status);

CREATE OR REPLACE FUNCTION flop_points_ledger_append_only()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'flop_points_ledger is append-only';
END;
$$;

DROP TRIGGER IF EXISTS flop_points_ledger_no_update ON flop_points_ledger;
CREATE TRIGGER flop_points_ledger_no_update
    BEFORE UPDATE OR DELETE ON flop_points_ledger
    FOR EACH ROW EXECUTE FUNCTION flop_points_ledger_append_only();

DROP TRIGGER IF EXISTS flop_points_ledger_no_truncate ON flop_points_ledger;
CREATE TRIGGER flop_points_ledger_no_truncate
    BEFORE TRUNCATE ON flop_points_ledger
    FOR EACH STATEMENT EXECUTE FUNCTION flop_points_ledger_append_only();

CREATE TABLE IF NOT EXISTS flop_routed_executions (
    id                     BIGSERIAL PRIMARY KEY,
    request_id             TEXT NOT NULL UNIQUE,
    hold_id                TEXT NOT NULL DEFAULT '',
    pubkey_hex             TEXT NOT NULL CHECK (length(pubkey_hex) = 64),
    miner_ss58             TEXT NOT NULL,
    model                  TEXT NOT NULL,
    normalized_model       TEXT NOT NULL,
    funding                TEXT NOT NULL DEFAULT '',
    buyer_account_id_hash  TEXT NOT NULL DEFAULT '',
    paid_usdc_credits      BIGINT NOT NULL DEFAULT 0 CHECK (paid_usdc_credits >= 0),
    flop_gn                DOUBLE PRECISION NOT NULL DEFAULT 0,
    flop_channel_id        TEXT NOT NULL DEFAULT '',
    flop_settle_tx         TEXT NOT NULL DEFAULT '',
    bridge_proof_verified  BOOLEAN NOT NULL DEFAULT FALSE,
    executed_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_flop_routed_executions_pubkey
    ON flop_routed_executions (pubkey_hex, executed_at);

CREATE TABLE IF NOT EXISTS flop_miner_claims (
    pubkey_hex            TEXT NOT NULL UNIQUE CHECK (length(pubkey_hex) = 64),
    ss58_address          TEXT NOT NULL,
    account_id            TEXT NOT NULL,
    github_user_id        BIGINT NOT NULL CHECK (github_user_id > 0),
    claim_sig_hex         TEXT NOT NULL,
    challenge_nonce_hash  TEXT NOT NULL,
    display_handle        TEXT NOT NULL DEFAULT '',
    x_handle              TEXT NOT NULL DEFAULT '',
    status                TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'opted_out', 'revoked')),
    claimed_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_flop_miner_claims_display_handle_ci
    ON flop_miner_claims (LOWER(display_handle))
    WHERE display_handle != '';

CREATE INDEX IF NOT EXISTS idx_flop_miner_claims_github_status
    ON flop_miner_claims (github_user_id, status);

CREATE TABLE IF NOT EXISTS flop_claim_challenges (
    nonce_hash      TEXT PRIMARY KEY CHECK (length(nonce_hash) = 64),
    action          TEXT NOT NULL CHECK (action IN ('flop_miner_claim_v1', 'flop_miner_opt_out_v1', 'flop_miner_reenroll_v1')),
    pubkey_hex      TEXT NOT NULL CHECK (length(pubkey_hex) = 64),
    ss58_address    TEXT NOT NULL,
    account_id      TEXT NOT NULL DEFAULT '',
    github_user_id  BIGINT NULL,
    message         TEXT NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    consumed_at     TIMESTAMPTZ NULL
);

CREATE INDEX IF NOT EXISTS idx_flop_claim_challenges_expires
    ON flop_claim_challenges (expires_at);

CREATE TABLE IF NOT EXISTS flop_miner_opt_outs (
    pubkey_hex            TEXT PRIMARY KEY CHECK (length(pubkey_hex) = 64),
    ss58_address          TEXT NOT NULL,
    sig_hex               TEXT NOT NULL,
    challenge_nonce_hash  TEXT NOT NULL,
    opted_out_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS flop_campaign_audit_events (
    id           BIGSERIAL PRIMARY KEY,
    event_type   TEXT NOT NULL,
    pubkey_hex   TEXT NOT NULL DEFAULT '',
    actor        TEXT NOT NULL DEFAULT '',
    detail_json  JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_flop_campaign_audit_events_pubkey
    ON flop_campaign_audit_events (pubkey_hex, created_at);

CREATE TABLE IF NOT EXISTS flop_leaderboard_current (
    id            INT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    generated_at  TIMESTAMPTZ NOT NULL,
    payload       JSONB NOT NULL
);

-- ===== Strict Role Isolation =====
REVOKE ALL ON
    flop_miners_current,
    flop_miner_daily_snapshots,
    flop_points_ledger,
    flop_routed_executions,
    flop_miner_claims,
    flop_claim_challenges,
    flop_miner_opt_outs,
    flop_campaign_audit_events,
    flop_leaderboard_current
FROM PUBLIC, rewards_writer, stats_rollup, provider_portal, stats_reader;

REVOKE ALL ON SEQUENCE
    flop_points_ledger_id_seq,
    flop_routed_executions_id_seq,
    flop_campaign_audit_events_id_seq
FROM PUBLIC, rewards_writer, stats_rollup, provider_portal, stats_reader;

GRANT USAGE ON SCHEMA public TO flop_campaign_writer;

GRANT SELECT, INSERT, UPDATE, DELETE ON
    flop_miners_current,
    flop_miner_daily_snapshots,
    flop_routed_executions,
    flop_miner_claims,
    flop_claim_challenges,
    flop_miner_opt_outs,
    flop_leaderboard_current
TO flop_campaign_writer;

GRANT SELECT, INSERT ON
    flop_points_ledger,
    flop_campaign_audit_events
TO flop_campaign_writer;

GRANT USAGE, SELECT ON SEQUENCE
    flop_points_ledger_id_seq,
    flop_routed_executions_id_seq,
    flop_campaign_audit_events_id_seq
TO flop_campaign_writer;

-- stats_reader receives SELECT ONLY on the precomputed public projection.
GRANT SELECT ON flop_leaderboard_current TO stats_reader;

-- Explicitly ensure flop_campaign_writer has zero access to SPEC-021, SPEC-022,
-- Genesis Season 1, stats, and provider tables.
DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'provider_rewards_ledger',
        'wallet_daily_malibu_emission',
        'provider_emission_state',
        'provider_payout_addresses_proj',
        'malibu_reward_audit_events',
        'malibu_epoch_disposition_facts',
        'malibu_epoch_disposition_subject_memberships',
        'malibu_stake_events',
        'ledger_request_credit_spec022_verified_audit',
        'routed_billing_charges',
        'genesis_season1_slots',
        'stats_overview_current',
        'stats_timeseries_rpm_30m',
        'stats_timeseries_tpm_30m',
        'stats_timeseries_daily',
        'stats_leaderboard_24h',
        'stats_leaderboard_7d',
        'stats_leaderboard_30d',
        'stats_leaderboard_all',
        'stats_routability_current',
        'stats_components_health',
        'stats_late_events',
        'stats_rewards_populated',
        'stats_intake_current',
        'partner_keys',
        'provider_visibility',
        'provider_visibility_audit',
        'provider_identities',
        'provider_hardware_profiles'
    ]
    LOOP
        IF to_regclass('public.' || tbl) IS NOT NULL THEN
            EXECUTE format('REVOKE ALL ON TABLE %I FROM flop_campaign_writer', tbl);
        END IF;
    END LOOP;
END
$$;
