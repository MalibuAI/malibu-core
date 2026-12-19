-- Hourly pre-aggregates for the stats rollup.
--
-- The overview and leaderboard ticks used to re-scan the whole mirrored
-- ledger (ledger_request_credits, routed_billing_charges) on every run, so
-- their cost grew with total history. This migration adds:
--
--   * stats_lrc_hourly / stats_routed_hourly: one row per (UTC hour,
--     provider) holding the same sums the rollup used to compute from raw
--     rows (qualifying rows only; the authenticated-provider filter is still
--     applied when reading, so a provider that becomes authenticated later is
--     counted exactly as before).
--   * stats_rollup_hourly_dirty: hours whose source rows changed since their
--     bucket was last computed. Row triggers on the mirrored tables mark the
--     hour of every inserted, deleted or relevantly-updated row. The rollup
--     recomputes dirty hours, and readers treat a still-dirty hour as raw rows,
--     so a read never uses a stale bucket.
--   * Indexes that make the remaining raw reads range scans: ledger ts_utc,
--     the late-events change watermark, and stats_late_events dedup.
--
-- Concurrency: the trigger takes a row lock on the dirty row (ON CONFLICT DO
-- UPDATE locks the row even when its WHERE is false). The rollup deletes a
-- dirty row before recomputing that hour in the same transaction, so it waits
-- for any writer still holding the lock and then reads that writer's rows.
--
-- The mirrored tables can be created after this migration on a fresh host.
-- stats_rollup_install_hourly_buckets() installs the triggers and indexes for
-- whichever source tables exist, empties their buckets and marks every hour
-- that has rows as dirty. It is safe to re-run. Until it has run for a source,
-- the rollup reads that source's raw rows.

CREATE TABLE IF NOT EXISTS stats_lrc_hourly (
    hour_start        TIMESTAMPTZ NOT NULL,
    provider_id       TEXT NOT NULL,
    requests          BIGINT NOT NULL,
    prompt_tokens     BIGINT NOT NULL,
    completion_tokens BIGINT NOT NULL,
    provider_credits  BIGINT NOT NULL,
    first_ts          TIMESTAMPTZ NOT NULL,
    last_ts           TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (hour_start, provider_id)
);

CREATE INDEX IF NOT EXISTS idx_stats_lrc_hourly_provider
    ON stats_lrc_hourly (provider_id, hour_start);

CREATE TABLE IF NOT EXISTS stats_routed_hourly (
    hour_start        TIMESTAMPTZ PRIMARY KEY,
    requests          BIGINT NOT NULL,
    prompt_tokens     BIGINT NOT NULL,
    completion_tokens BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS stats_rollup_hourly_dirty (
    source     TEXT NOT NULL CHECK (source IN ('lrc', 'routed')),
    hour_start TIMESTAMPTZ NOT NULL,
    marked_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (source, hour_start)
);

CREATE INDEX IF NOT EXISTS idx_stats_late_events_source_billing_row
    ON stats_late_events (source_billing_row);

CREATE OR REPLACE FUNCTION stats_rollup_mark_hour_dirty(p_source TEXT, p_ts TIMESTAMPTZ)
RETURNS void
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    INSERT INTO public.stats_rollup_hourly_dirty AS d (source, hour_start)
    VALUES (p_source, date_trunc('hour', p_ts, 'UTC'))
    ON CONFLICT (source, hour_start) DO UPDATE
       SET marked_at = EXCLUDED.marked_at
     WHERE d.marked_at < EXCLUDED.marked_at;
$$;

CREATE OR REPLACE FUNCTION stats_lrc_hourly_mark_dirty()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM public.stats_rollup_mark_hour_dirty('lrc', NEW.ts_utc);
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM public.stats_rollup_mark_hour_dirty('lrc', OLD.ts_utc);
    ELSE
        PERFORM public.stats_rollup_mark_hour_dirty('lrc', NEW.ts_utc);
        IF date_trunc('hour', OLD.ts_utc, 'UTC') <> date_trunc('hour', NEW.ts_utc, 'UTC') THEN
            PERFORM public.stats_rollup_mark_hour_dirty('lrc', OLD.ts_utc);
        END IF;
    END IF;
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION stats_routed_hourly_mark_dirty()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM public.stats_rollup_mark_hour_dirty('routed', NEW.charged_at);
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM public.stats_rollup_mark_hour_dirty('routed', OLD.charged_at);
    ELSE
        PERFORM public.stats_rollup_mark_hour_dirty('routed', NEW.charged_at);
        IF date_trunc('hour', OLD.charged_at, 'UTC') <> date_trunc('hour', NEW.charged_at, 'UTC') THEN
            PERFORM public.stats_rollup_mark_hour_dirty('routed', OLD.charged_at);
        END IF;
    END IF;
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION stats_rollup_install_hourly_buckets()
RETURNS void
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF to_regclass('public.ledger_request_credits') IS NOT NULL THEN
        LOCK TABLE public.ledger_request_credits IN SHARE ROW EXCLUSIVE MODE;
        CREATE INDEX IF NOT EXISTS idx_lrc_mirror_ts
            ON public.ledger_request_credits (ts_utc);
        CREATE INDEX IF NOT EXISTS idx_lrc_mirror_changed_at
            ON public.ledger_request_credits ((GREATEST(created_at_utc, COALESCE(updated_at_utc, created_at_utc))));
        DROP TRIGGER IF EXISTS stats_lrc_hourly_dirty_ins_del ON public.ledger_request_credits;
        DROP TRIGGER IF EXISTS stats_lrc_hourly_dirty_upd ON public.ledger_request_credits;
        CREATE TRIGGER stats_lrc_hourly_dirty_ins_del
            AFTER INSERT OR DELETE ON public.ledger_request_credits
            FOR EACH ROW EXECUTE FUNCTION public.stats_lrc_hourly_mark_dirty();
        -- Only columns the buckets read. Other updates (settlement mode,
        -- privacy outcome, sweep re-upserts of unchanged rows) skip the trigger.
        CREATE TRIGGER stats_lrc_hourly_dirty_upd
            AFTER UPDATE ON public.ledger_request_credits
            FOR EACH ROW
            WHEN (OLD.ts_utc IS DISTINCT FROM NEW.ts_utc
               OR OLD.provider_id IS DISTINCT FROM NEW.provider_id
               OR OLD.request_id IS DISTINCT FROM NEW.request_id
               OR OLD.prompt_tokens IS DISTINCT FROM NEW.prompt_tokens
               OR OLD.completion_tokens IS DISTINCT FROM NEW.completion_tokens
               OR OLD.estimated_completion_tokens IS DISTINCT FROM NEW.estimated_completion_tokens
               OR OLD.usage_source IS DISTINCT FROM NEW.usage_source
               OR OLD.provider_credits IS DISTINCT FROM NEW.provider_credits
               OR OLD.fault_flag IS DISTINCT FROM NEW.fault_flag
               OR OLD.quarantined IS DISTINCT FROM NEW.quarantined)
            EXECUTE FUNCTION public.stats_lrc_hourly_mark_dirty();
        DELETE FROM public.stats_lrc_hourly;
        DELETE FROM public.stats_rollup_hourly_dirty WHERE source = 'lrc';
        INSERT INTO public.stats_rollup_hourly_dirty (source, hour_start)
        SELECT DISTINCT 'lrc', date_trunc('hour', ts_utc, 'UTC')
          FROM public.ledger_request_credits;
    END IF;

    IF to_regclass('public.routed_billing_charges') IS NOT NULL THEN
        LOCK TABLE public.routed_billing_charges IN SHARE ROW EXCLUSIVE MODE;
        DROP TRIGGER IF EXISTS stats_routed_hourly_dirty_ins_del ON public.routed_billing_charges;
        DROP TRIGGER IF EXISTS stats_routed_hourly_dirty_upd ON public.routed_billing_charges;
        CREATE TRIGGER stats_routed_hourly_dirty_ins_del
            AFTER INSERT OR DELETE ON public.routed_billing_charges
            FOR EACH ROW EXECUTE FUNCTION public.stats_routed_hourly_mark_dirty();
        CREATE TRIGGER stats_routed_hourly_dirty_upd
            AFTER UPDATE ON public.routed_billing_charges
            FOR EACH ROW
            WHEN (OLD.charged_at IS DISTINCT FROM NEW.charged_at
               OR OLD.request_id IS DISTINCT FROM NEW.request_id
               OR OLD.prompt_tokens IS DISTINCT FROM NEW.prompt_tokens
               OR OLD.completion_tokens IS DISTINCT FROM NEW.completion_tokens
               OR OLD.settle_reason IS DISTINCT FROM NEW.settle_reason)
            EXECUTE FUNCTION public.stats_routed_hourly_mark_dirty();
        DELETE FROM public.stats_routed_hourly;
        DELETE FROM public.stats_rollup_hourly_dirty WHERE source = 'routed';
        INSERT INTO public.stats_rollup_hourly_dirty (source, hour_start)
        SELECT DISTINCT 'routed', date_trunc('hour', charged_at, 'UTC')
          FROM public.routed_billing_charges;
    END IF;
END
$$;

REVOKE ALL ON FUNCTION stats_rollup_mark_hour_dirty(TEXT, TIMESTAMPTZ) FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_lrc_hourly_mark_dirty() FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_routed_hourly_mark_dirty() FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_rollup_install_hourly_buckets() FROM PUBLIC;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'stats_rollup') THEN
        GRANT SELECT, INSERT, DELETE ON stats_lrc_hourly TO stats_rollup;
        GRANT SELECT, INSERT, DELETE ON stats_routed_hourly TO stats_rollup;
        GRANT SELECT, DELETE ON stats_rollup_hourly_dirty TO stats_rollup;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'stats_reader') THEN
        REVOKE ALL ON stats_lrc_hourly FROM stats_reader;
        REVOKE ALL ON stats_routed_hourly FROM stats_reader;
        REVOKE ALL ON stats_rollup_hourly_dirty FROM stats_reader;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'provider_portal') THEN
        REVOKE ALL ON stats_lrc_hourly FROM provider_portal;
        REVOKE ALL ON stats_routed_hourly FROM provider_portal;
        REVOKE ALL ON stats_rollup_hourly_dirty FROM provider_portal;
    END IF;
END
$$;

SELECT stats_rollup_install_hourly_buckets();
