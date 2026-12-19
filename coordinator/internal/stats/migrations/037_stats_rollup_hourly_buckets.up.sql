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
--   * stats_lrc_multi_requests: ledger requests with two or more qualifying
--     rows (for example a retry credited on another provider). Bucket
--     `requests` counts only single-row requests; readers add an exact
--     COUNT(DISTINCT request_id) over these, so request counts stay equal to
--     the raw COUNT(DISTINCT request_id) for every window and grouping.
--   * stats_rollup_hourly_dirty: hours whose source rows changed since their
--     bucket was last computed. Row triggers on the mirrored tables mark the
--     hour of every inserted, deleted or relevantly-updated row, and of every
--     other row of the same request when that request has several rows. The
--     rollup recomputes dirty hours, and readers treat a still-dirty hour as
--     raw rows, so a read never uses a stale bucket.
--   * stats_rollup_hourly_meta: the bucket definition version each source was
--     installed with. The rollup uses buckets only when it matches its own
--     version, so a later change to the bucket definition must ship a
--     migration that re-runs the install.
--   * Indexes that make the remaining raw reads range scans: ledger ts_utc,
--     the late-events change watermark, and stats_late_events dedup.
--
-- Concurrency: the trigger takes a row lock on the dirty row (ON CONFLICT DO
-- UPDATE locks the row even when its WHERE is false). The rollup deletes a
-- dirty row before recomputing that hour in the same READ COMMITTED
-- transaction, so it waits for any writer still holding the lock and then
-- reads that writer's rows.
--
-- The mirrored tables can be created after this migration on a fresh host.
-- stats_rollup_install_hourly_buckets() installs the triggers and indexes for
-- whichever source tables exist, empties their buckets, rebuilds the
-- multi-row request list and marks every hour that has rows as dirty. It is
-- safe to re-run. Until it has run for a source, the rollup reads that
-- source's raw rows (and logs that it does).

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

CREATE TABLE IF NOT EXISTS stats_lrc_multi_requests (
    request_id TEXT PRIMARY KEY,
    first_ts   TIMESTAMPTZ NOT NULL,
    last_ts    TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_stats_lrc_multi_requests_last_ts
    ON stats_lrc_multi_requests (last_ts);

CREATE TABLE IF NOT EXISTS stats_rollup_hourly_dirty (
    source     TEXT NOT NULL CHECK (source IN ('lrc', 'routed')),
    hour_start TIMESTAMPTZ NOT NULL,
    marked_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (source, hour_start)
);

CREATE TABLE IF NOT EXISTS stats_rollup_hourly_meta (
    source             TEXT PRIMARY KEY CHECK (source IN ('lrc', 'routed')),
    definition_version INTEGER NOT NULL,
    installed_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_stats_late_events_source_billing_row
    ON stats_late_events (source_billing_row);

-- Marks one hour dirty. NULL timestamps (possible only on very old mirror
-- schemas) are skipped rather than failing the mirror write. lock_timeout
-- bounds how long a mirror write can wait behind a rollup refresh, which
-- holds the dirty row only while it recomputes one hour.
CREATE OR REPLACE FUNCTION stats_rollup_mark_hour_dirty(p_source TEXT, p_ts TIMESTAMPTZ)
RETURNS void
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
SET lock_timeout = '10s'
AS $$
    INSERT INTO public.stats_rollup_hourly_dirty AS d (source, hour_start)
    SELECT p_source, date_trunc('hour', p_ts, 'UTC')
     WHERE p_ts IS NOT NULL
    ON CONFLICT (source, hour_start) DO UPDATE
       SET marked_at = EXCLUDED.marked_at
     WHERE d.marked_at < EXCLUDED.marked_at;
$$;

-- Keeps stats_lrc_multi_requests exact for one request and marks the hours
-- of all its rows dirty when it has more than one row, because a change to
-- one row can change whether the request counts as single-row in another
-- hour's bucket. Single-row requests (the normal case) cost two index probes.
CREATE OR REPLACE FUNCTION stats_lrc_hourly_sync_request(p_request_id TEXT)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_rows BIGINT;
    v_ts   TIMESTAMPTZ;
BEGIN
    -- Assumes one writer at a time per request_id (the billing mirror holds
    -- its advisory lock for the whole run). Two concurrent transactions each
    -- adding one row of the same request would both see one row here and
    -- skip the multi table. Any backfill tool must take the mirror's lock.
    IF p_request_id IS NULL THEN
        RETURN;
    END IF;
    SELECT COUNT(*) INTO v_rows
      FROM public.ledger_request_credits
     WHERE request_id = p_request_id;
    IF v_rows <= 1 AND NOT EXISTS (
        SELECT 1 FROM public.stats_lrc_multi_requests WHERE request_id = p_request_id
    ) THEN
        RETURN;
    END IF;
    FOR v_ts IN
        SELECT DISTINCT date_trunc('hour', ts_utc, 'UTC')
          FROM public.ledger_request_credits
         WHERE request_id = p_request_id
         ORDER BY 1
    LOOP
        PERFORM public.stats_rollup_mark_hour_dirty('lrc', v_ts);
    END LOOP;
    DELETE FROM public.stats_lrc_multi_requests WHERE request_id = p_request_id;
    INSERT INTO public.stats_lrc_multi_requests (request_id, first_ts, last_ts)
    SELECT p_request_id, MIN(ts_utc), MAX(ts_utc)
      FROM public.ledger_request_credits
     WHERE request_id = p_request_id
       -- Same rule as lrcSource.qualify in rollup/buckets.go (pinned there).
       AND fault_flag = 'none' AND quarantined = FALSE
    HAVING COUNT(*) > 1;
END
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
        PERFORM public.stats_lrc_hourly_sync_request(NEW.request_id);
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM public.stats_rollup_mark_hour_dirty('lrc', OLD.ts_utc);
        PERFORM public.stats_lrc_hourly_sync_request(OLD.request_id);
    ELSE
        PERFORM public.stats_rollup_mark_hour_dirty('lrc', NEW.ts_utc);
        IF date_trunc('hour', OLD.ts_utc, 'UTC') IS DISTINCT FROM date_trunc('hour', NEW.ts_utc, 'UTC') THEN
            PERFORM public.stats_rollup_mark_hour_dirty('lrc', OLD.ts_utc);
        END IF;
        PERFORM public.stats_lrc_hourly_sync_request(NEW.request_id);
        IF OLD.request_id IS DISTINCT FROM NEW.request_id THEN
            PERFORM public.stats_lrc_hourly_sync_request(OLD.request_id);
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
        IF date_trunc('hour', OLD.charged_at, 'UTC') IS DISTINCT FROM date_trunc('hour', NEW.charged_at, 'UTC') THEN
            PERFORM public.stats_rollup_mark_hour_dirty('routed', OLD.charged_at);
        END IF;
    END IF;
    RETURN NULL;
END
$$;

-- TRUNCATE skips row triggers. Clear the source's derived state so no bucket
-- outlives its rows.
CREATE OR REPLACE FUNCTION stats_rollup_hourly_truncated()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_TABLE_NAME = 'ledger_request_credits' THEN
        DELETE FROM public.stats_lrc_hourly;
        DELETE FROM public.stats_lrc_multi_requests;
        DELETE FROM public.stats_rollup_hourly_dirty WHERE source = 'lrc';
    ELSIF TG_TABLE_NAME = 'routed_billing_charges' THEN
        DELETE FROM public.stats_routed_hourly;
        DELETE FROM public.stats_rollup_hourly_dirty WHERE source = 'routed';
    END IF;
    RETURN NULL;
END
$$;

-- Bucket definition version. Must equal bucketDefinitionVersion in
-- coordinator/internal/stats/rollup/buckets.go.
CREATE OR REPLACE FUNCTION stats_rollup_install_hourly_buckets()
RETURNS void
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_version CONSTANT INTEGER := 1;
BEGIN
    -- Fail instead of queueing behind a long writer: a queued SHARE ROW
    -- EXCLUSIVE request would block every later mirror write. Re-run later.
    PERFORM set_config('lock_timeout', '30s', true);
    IF to_regclass('public.ledger_request_credits') IS NOT NULL THEN
        LOCK TABLE public.ledger_request_credits IN SHARE ROW EXCLUSIVE MODE;
        CREATE INDEX IF NOT EXISTS idx_lrc_mirror_ts
            ON public.ledger_request_credits (ts_utc);
        CREATE INDEX IF NOT EXISTS idx_lrc_mirror_changed_at
            ON public.ledger_request_credits ((GREATEST(created_at_utc, COALESCE(updated_at_utc, created_at_utc))));
        -- The request_id lookups in stats_lrc_hourly_sync_request use the
        -- mirror's idx_lrc_mirror_unique_attempt (request_id, attempt_n,
        -- provider_id), created with the table.
        DROP TRIGGER IF EXISTS stats_lrc_hourly_dirty_ins_del ON public.ledger_request_credits;
        DROP TRIGGER IF EXISTS stats_lrc_hourly_dirty_upd ON public.ledger_request_credits;
        DROP TRIGGER IF EXISTS stats_lrc_hourly_truncate ON public.ledger_request_credits;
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
        CREATE TRIGGER stats_lrc_hourly_truncate
            AFTER TRUNCATE ON public.ledger_request_credits
            FOR EACH STATEMENT EXECUTE FUNCTION public.stats_rollup_hourly_truncated();
        DELETE FROM public.stats_lrc_hourly;
        DELETE FROM public.stats_lrc_multi_requests;
        INSERT INTO public.stats_lrc_multi_requests (request_id, first_ts, last_ts)
        SELECT request_id, MIN(ts_utc), MAX(ts_utc)
          FROM public.ledger_request_credits
         -- Same rule as lrcSource.qualify in rollup/buckets.go (pinned there).
         WHERE fault_flag = 'none' AND quarantined = FALSE
         GROUP BY request_id
        HAVING COUNT(*) > 1;
        DELETE FROM public.stats_rollup_hourly_dirty WHERE source = 'lrc';
        INSERT INTO public.stats_rollup_hourly_dirty (source, hour_start)
        SELECT DISTINCT 'lrc', date_trunc('hour', ts_utc, 'UTC')
          FROM public.ledger_request_credits
         WHERE ts_utc IS NOT NULL;
        INSERT INTO public.stats_rollup_hourly_meta (source, definition_version)
        VALUES ('lrc', v_version)
        ON CONFLICT (source) DO UPDATE
           SET definition_version = EXCLUDED.definition_version, installed_at = now();
    END IF;

    IF to_regclass('public.routed_billing_charges') IS NOT NULL THEN
        LOCK TABLE public.routed_billing_charges IN SHARE ROW EXCLUSIVE MODE;
        DROP TRIGGER IF EXISTS stats_routed_hourly_dirty_ins_del ON public.routed_billing_charges;
        DROP TRIGGER IF EXISTS stats_routed_hourly_dirty_upd ON public.routed_billing_charges;
        DROP TRIGGER IF EXISTS stats_routed_hourly_truncate ON public.routed_billing_charges;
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
        CREATE TRIGGER stats_routed_hourly_truncate
            AFTER TRUNCATE ON public.routed_billing_charges
            FOR EACH STATEMENT EXECUTE FUNCTION public.stats_rollup_hourly_truncated();
        DELETE FROM public.stats_routed_hourly;
        DELETE FROM public.stats_rollup_hourly_dirty WHERE source = 'routed';
        INSERT INTO public.stats_rollup_hourly_dirty (source, hour_start)
        SELECT DISTINCT 'routed', date_trunc('hour', charged_at, 'UTC')
          FROM public.routed_billing_charges
         WHERE charged_at IS NOT NULL;
        INSERT INTO public.stats_rollup_hourly_meta (source, definition_version)
        VALUES ('routed', v_version)
        ON CONFLICT (source) DO UPDATE
           SET definition_version = EXCLUDED.definition_version, installed_at = now();
    END IF;
END
$$;

REVOKE ALL ON FUNCTION stats_rollup_mark_hour_dirty(TEXT, TIMESTAMPTZ) FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_lrc_hourly_sync_request(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_lrc_hourly_mark_dirty() FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_routed_hourly_mark_dirty() FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_rollup_hourly_truncated() FROM PUBLIC;
REVOKE ALL ON FUNCTION stats_rollup_install_hourly_buckets() FROM PUBLIC;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'stats_rollup') THEN
        GRANT SELECT, INSERT, DELETE ON stats_lrc_hourly TO stats_rollup;
        GRANT SELECT, INSERT, DELETE ON stats_routed_hourly TO stats_rollup;
        GRANT SELECT ON stats_lrc_multi_requests TO stats_rollup;
        GRANT SELECT, DELETE ON stats_rollup_hourly_dirty TO stats_rollup;
        GRANT SELECT ON stats_rollup_hourly_meta TO stats_rollup;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'stats_reader') THEN
        REVOKE ALL ON stats_lrc_hourly FROM stats_reader;
        REVOKE ALL ON stats_routed_hourly FROM stats_reader;
        REVOKE ALL ON stats_lrc_multi_requests FROM stats_reader;
        REVOKE ALL ON stats_rollup_hourly_dirty FROM stats_reader;
        REVOKE ALL ON stats_rollup_hourly_meta FROM stats_reader;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'provider_portal') THEN
        REVOKE ALL ON stats_lrc_hourly FROM provider_portal;
        REVOKE ALL ON stats_routed_hourly FROM provider_portal;
        REVOKE ALL ON stats_lrc_multi_requests FROM provider_portal;
        REVOKE ALL ON stats_rollup_hourly_dirty FROM provider_portal;
        REVOKE ALL ON stats_rollup_hourly_meta FROM provider_portal;
    END IF;
END
$$;

SELECT stats_rollup_install_hourly_buckets();
