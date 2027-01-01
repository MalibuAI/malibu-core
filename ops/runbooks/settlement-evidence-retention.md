# Settlement evidence retention (SPEC-022 R-15)

Related: #1793. This runbook covers the retention job that moves settled
SPEC-022 evidence out of the hot coordinator SQLite database. The rows it moves
are route snapshots, receipt verdicts, attempt outputs, compute-integrity
captures, delivered audit-outbox rows, and the matching mirrored rows in the
`coordinator.db.route-snapshots` journal. The job writes them to a compressed,
checksummed archive on the coordinator host, verifies the archive by reading it
back, and deletes only rows that match it column for column. It never deletes
ledger credits, operator credits, payouts, settlement windows, or quarantine
resolutions.

Retention is **on by default**. Once the release is deployed, it runs nightly
at 03:00 UTC with the bounds below and needs no operator step. The kill switch
is `billing.retention.enabled: false` plus SIGHUP.

Before any Pearl step, read `docs/runbooks/pearl-coordinator-rollout.md` and
tell the operator the expected downtime. Live changes go through
`scripts/ops/station-runtime.sh` (status, next, then `next --run`). The
`coordinator.yaml` edits below are manual operator steps.

## What is eligible

The job works on whole requests. A request leaves hot storage only when every
one of these is true:

- No ledger credit for the request is quarantined.
- Every credit qualifies for payment (`spec022_qualified_request_credits`),
  whether or not it has matured (SPEC-005 §7.9).
- No credit has a force-credit hold or any other quarantine resolution.
- Every credit is either unsettled with no payout id, or settled into a
  `ready` or `consumed` (never `voided`) payout. Since SPEC-022 v0.4.5 a
  credit does not have to be settled: its tombstone keeps it payable, and the
  weekly settlement settles it through the tombstone into the same payout
  with the same sums.
- Every credit was created, and every verdict closed, before the finality
  point T (`cutoff_window_end_utc` / `credit_age_cutoff_utc` in the report).
  T is the earlier of now minus `verdict_close_grace_hours` (default 48) and
  the start of the newest completed nightly reconcile, but never earlier than
  the reconcile horizon (nightly and startup windows plus the recovery grace
  and a day). With the nightly reconcile running, evidence leaves about two
  days after its verdict closed instead of after two settlement windows.
- Every verdict is closed, and none is pending or quarantined.
- Every audit-outbox row is drained, and none is poisoned.
- Every attempt-output journal row is materialized.
- Every route-snapshot journal row is mirrored, with the same digest.
- The request does not hold its provider's earliest verified verdict. That
  verdict is the referral evidence, so it stays hot.
- No attempt is relay-blind (SPEC-022 R-14). The gateway's relay-blind
  recovery reads coverage from the route snapshot, so those requests stay hot.
- Every account scope on the request's credits and verdicts has a route
  snapshot, and at deletion every scope's settlement finality is closed. The
  job stores that finality with the deletion, so a buyer reservation still
  held at the gateway settles from it later.
- Every route snapshot the SPEC-047-R012 pool-proven rollup counts
  (enforce-mode `pool_manifest` snapshots with a `pool_id`) is held, with its
  finality, in `pool_proven_rollup_attempts`; until the rollup refresh
  records it, the request stays hot
  (`skipped_requests.pool_proven_rollup_pending`).

With `billing.retention.terminal_holds.payable_enabled` (off by default,
§8c), a request whose credits are all settled into a live payout, and whose
credits and verdicts are all older than `after_days`, is no longer held for a
quarantined verdict, a scope without a route snapshot, or an open finality.

## Configuration

`coordinator.yaml`, `billing.retention` (all reloadable with SIGHUP):

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `true` | Arms the nightly 03:00 UTC run and `POST .../run`. `false` is the kill switch. Dry runs work either way. |
| `archive_dir` | empty | Absolute directory for `settlement-evidence-*.jsonl.gz` archives and their `.manifest.json` files. Empty means `retention-archive/` in the directory of the coordinator database file (for a database at `/var/lib/macprovider/coordinator.db`: `/var/lib/macprovider/retention-archive/`). Created with mode `0700` on first use. |
| `archive_min_free_bytes` | `21474836480` (20 GiB) | A run that would write a new archive is refused (`refused_archive_disk_low`) while the archive filesystem has less free space. `0` disables this bound. |
| `archive_min_free_percent` | `10` | Same, as a percentage of the archive filesystem. `0` disables this bound. |
| `verdict_close_grace_hours` | `48` | Grace after verdict close before evidence may leave (SPEC-022 R-15.2), in `[24, 720]` and above `settlement.startup_reconcile_window_hours`. |
| `min_settlement_cycles` | `2` | Still loads and is validated (floor 2); no longer gates evidence retention since SPEC-022 v0.4.5. |
| `batch_size` | `50` | Most requests deleted per `BEGIN IMMEDIATE` transaction. The job takes fewer when they would hold the writer for longer than about 50 ms. |
| `batch_pause_ms` | `200` | Pause after a delete batch or vacuum step that a live write had to wait for. After any other one the pause is twice its duration, at most this value. |
| `max_requests_per_run` | `20000` | Requests per archive (the key keeps its old name so existing configs load). A run drains: it writes, verifies, and deletes archive after archive along a scan lap (below) until the lap completes, `max_scan_rows_per_run` is reached, or `run_budget_minutes` is spent. Memory does not grow with it: requests are streamed into the archive one at a time, and deletion re-reads the archive one batch at a time (at most `batch_size` requests; a batch is also flushed once it reaches 16 MiB of archived payload, so it can exceed 16 MiB by at most one request). |
| `max_scan_rows_per_run` | `5000000` | Ledger credits scanned per run, a backstop: the run budget is normally the limit. Laps start at the archived low watermark, so a run does not re-walk archived credits; a lap that hits this bound continues in the next run. |
| `run_budget_minutes` | `240` | Wall-clock budget of one run, in `[1, 240]`. Deletion runs at a low duty cycle, so a short budget can leave a backlog. Retention and the ledger rollup that follows each have this budget; incremental vacuum adds at most 5 minutes per database file. Checked between scan chunks, between archives, and between delete batches; an archive cut short stays pending and the next run resumes it, skipping the requests it already deleted. |
| `incremental_vacuum_pages` | `2048` | Pages released per step. A step runs as several `PRAGMA incremental_vacuum` transactions of at most 256 pages each, so no single transaction holds the writer for long. |
| `incremental_vacuum_max_steps` | `256` | Steps per run, per database file. |
| `offhost_verify_command` | empty | Optional. Absolute argv. The job appends `<archive_path> <sha256_hex>`. Exit 0 means that checksum is confirmed at an off-host destination. When set, it is an extra check before deletion; when empty, nothing is skipped. |
| `offhost_verify_timeout_seconds` | `300` | Limit for one verify command. |

### Scan laps, the watermark, and the holds table

A lap walks the ledger from the archived low watermark to its end, across as
many runs as it takes. Every credit at or below the watermark is archived,
kept hot for good (`provider_first_verified_verdict`, `relay_blind_attempt`,
`credit_quarantine_resolution`, `already_archived`), or named in the holds
table (`settlement_evidence_retention_holds`). The holds table takes requests
that may still become eligible but can stay that way for a long time: old
unsettled credits (an unresolved quarantine, a provider below the minimum
payout), an open verdict, an undelivered outbox row, a deletion re-check
refusal, and so on. Each lap starts by re-checking every hold below the lap
start: a hold that now qualifies is archived, a permanent one is dropped.
Only too-young credits (inside the reconcile horizon, or settled into a
window less than `min_settlement_cycles` old) pin the watermark; they sit at
the end of the ledger.

When a lap completes, the watermark moves up and the run stops:
`stop_reason` is `drained` when that lap found no eligible request, else
`lap_complete`. `backlog_drained` is persisted and means caught up: it is
true while the last completed lap selected no overdue request. A request is
overdue when the ledger walk selected it (not a hold that cleared) and it
was already eligible at the caught-up horizon, the finality point minus 24
hours and `run_budget_minutes`. Under steady traffic every nightly lap
finds the requests that crossed the finality point since the previous run;
they are not a backlog, so a caught-up lap reports drained with a non-zero
`last_lap_eligible_requests` and `last_lap_overdue_requests=0`. After the
upgrade that adds the count, a lap already in progress reports
`last_lap_overdue_requests=-1` (unknown) and the next lap decides. The
count compares stamps, so one not-drained night after coordinator downtime
across 03:00 UTC or a stalled nightly reconcile is expected; the next lap
decides. The conversion gate also needs that lap to have completed within
36 hours.

### Optional off-host verify command contract

Retention does not need an off-host copy to delete: the local archive is
re-read and checked before anything leaves. An operator who also wants an
off-host copy confirmed before deletion configures this command. It runs
without a shell and with a minimal `PATH`. It may copy the
archive and its manifest to the off-host destination itself. It must exit 0
only after it has read back the remote file's SHA-256 and compared it with the
second argument. Any other exit refuses deletion and leaves the archive in the
`exported` state. The next run resumes that archive and does not write a new
one. Keep the script outside the repository and make it root-owned and not
writable by group or other. Example shape, with placeholders:

```bash
#!/usr/bin/env bash
set -euo pipefail
archive="$1"; want="$2"
rsync -a "$archive" "$archive.manifest.json" <backup-host>:<backup-dir>/
got="$(ssh <backup-host> sha256sum "<backup-dir>/$(basename "$archive")" | cut -d' ' -f1)"
[ "$got" = "$want" ]
```

## 1. Deploy the code (retention on)

1. `scripts/ops/station-runtime.sh status`, then `next`, then
   `MACPROVIDER_OPS_OWNER=<label> scripts/ops/station-runtime.sh next --run`
   for each step of the runtime train. State the downtime from
   `docs/runbooks/pearl-coordinator-rollout.md` first.
2. On startup, the migration creates `settlement_evidence_archives`,
   `settlement_evidence_archived_credits`,
   `settlement_evidence_archived_verdict_counts`, and
   `settlement_evidence_retention_state`. It also rebuilds the payable view
   with the archived-credit branch and records billing compatibility floor 4
   (section 6: from here on, roll forward only).
3. Each nightly run drains for up to `run_budget_minutes`: archives of at
   most `max_requests_per_run` requests, deleted at most `batch_size`
   requests per transaction. Transactions are sized to hold the writer for
   about 50 ms, with a pause after each, and no new one starts while the
   WAL file is above 128 MiB (for at most a minute at a time, so a pinned
   WAL slows the run but does not stop it; above 512 MiB no transaction
   starts). A backlog larger than one
   budget drains over several nights. The run's log line reports:
   - `longest_write_hold_ms`, `contended_batches` (delete transactions that
     a live write waited for, out of `delete_batches`; writers that wait inside
     SQLite on another handle are not counted), and `wal_wait_ms`;
   - `stop_reason`: `drained`, `lap_complete`, `run_budget`, `scan_bound`,
     or `refused` (`status` names the refusal; `archives` and
     `deleted_requests` still count what the run deleted before it);
   - `backlog_drained`, `laps_completed`, `lap_eligible_requests`,
     `last_lap_eligible_requests`, `last_lap_overdue_requests` (the
     eligible requests past the caught-up horizon that decide
     `backlog_drained`), `watermark_credit_id`, and
     `held_requests` (the holds table);
   - `last_lap_skipped`: the last completed lap's skip counts by reason;
   - `backlog_candidate_credits`: the held requests plus the settled,
     unarchived credits above the watermark past both cutoffs, an upper
     bound of the remaining eligible backlog (`-1` if not computed);
   - `auto_vacuum` per database file.

   A drained backlog does not bring `backlog_candidate_credits` to zero:
   its floor is the held requests and the too-young credits, and
   `last_lap_skipped` names them by reason. `backlog_drained=true` is
   the drain signal. A watermark that climbs and a
   `last_lap_overdue_requests` that falls night over night mean draining. To hold
   retention off for this deploy, set `billing.retention.enabled: false`
   in `coordinator.yaml` before the runtime train step.

## 2. Dry run

```bash
curl -fsS -H "Authorization: Bearer $OPERATOR_KEY" \
  http://127.0.0.1:8444/admin/ledger/settlement-evidence-retention
```

The report has:

- `cutoff_window_end_utc`: the settlement-window finality point;
- `credit_age_cutoff_utc`: the reconcile horizon;
- `eligible_requests`: what the next new archive would hold (at most
  `max_requests_per_run`; the run itself drains further, and resumes a
  pending archive first);
- `tables.<table>.rows` and `tables.<table>.payload_bytes`: the summed column
  lengths, an estimate of what leaves;
- `skipped_requests` counts by reason.

`cutoff_window_end_utc` is empty until three or more weekly settlements have
completed. Use the dry run to preview what the next nightly run moves. A dry
run scans at most `max_scan_rows_per_run` credits from the
lap cursor and writes nothing.

## 3. Watching the first live run

1. Check that the archive filesystem (default: the database's filesystem,
   `retention-archive/` next to the database) has room above the free-space
   floor for the dry-run payload. Gzip usually makes the archive several
   times smaller than the payload estimate. To put archives elsewhere, set
   an absolute `archive_dir` and reload with SIGHUP.
2. Optional: install an off-host verify command, test it by hand on a scratch
   file, set `offhost_verify_command`, and reload with SIGHUP.
3. Wait for the nightly run, or start one now. On Pearl, start it only
   through the ops entry point. Expected downtime: none, no restart.

   ```bash
   PEARL_RUNTIME_TASK=retention-run scripts/ops/station-runtime.sh status
   MACPROVIDER_OPS_OWNER=<session-label> PEARL_RUNTIME_TASK=retention-run \
     scripts/ops/station-runtime.sh next --run
   ```

   It holds the live-ops lock and calls the run route on Pearl's loopback
   admin listener. The operator key is read on Pearl from the running
   coordinator and never printed. It refuses in the ten minutes before the
   03:00 UTC nightly run (which waits for a run still in progress), and when the route answers `retention_busy`: the
   nightly retention or ledger rollup is running. It waits for this run's
   report, then prints `status`, `deleted_requests`, `backlog_drained`,
   `last_lap_overdue_requests` and `stop_reason`, and records them for the
   section 4 drain gate. The route runs retention only; the ledger rollup
   runs after the nightly retention. A lap the on-demand run completes
   updates the same state as a nightly lap, so it opens the drain gate the
   same way.

   On a lab or test coordinator (never Pearl, which would bypass the
   live-ops lock and the nightly-window guard), call the route directly:

   ```bash
   curl -fsS -X POST -H "Authorization: Bearer $OPERATOR_KEY" \
     http://127.0.0.1:8444/admin/ledger/settlement-evidence-retention/run
   curl -fsS -H "Authorization: Bearer $OPERATOR_KEY" \
     "http://127.0.0.1:8444/admin/ledger/settlement-evidence-retention?report=last"
   ```

4. The run is done when it reports `status: deleted`, with
   `deleted_requests`, `delete_batches`, `tables.<table>.deleted_rows`,
   `archive_file`, `archive_sha256`, and `archive_bytes` set;
   `archive_free_bytes` and `archive_disk_bytes` show the archive
   filesystem at the start of the run. Each nightly run logs a
   `settlement evidence retention: level=... status=... archive_bytes=...`
   line with these fields, next to the `settlement_evidence_retention`
   event. Other statuses:
   - `refused_archive_disk_low` (logged with `level=warn`): the archive
     filesystem is below `archive_min_free_bytes` or
     `archive_min_free_percent`, checked before the export and again every
     4 MiB of archive written. The partial archive is removed and nothing
     is deleted; the next run re-selects the same requests. Free space or
     move `archive_dir`.
   - `refused_offhost_unverified`: only with an off-host command configured.
     The archive is kept and nothing is deleted. Fix the command; the next
     run resumes this archive.
   - `refused_archive_invalid`: the archive failed its checksum, size, parse,
     or count check. It is marked `failed` and nothing is deleted. The next
     run writes a fresh archive.
   - `nothing_eligible`.

   `skipped_requests.hot_row_changed_since_archive` counts requests left hot
   because a row changed after export; the next archive picks them up.
   `route_snapshot_journal_kept_rows` counts archived journal rows left hot
   for the same reason. If a run stops after the main delete commits but
   before the journal step, the archive stays `exported` (or
   `offhost_verified`) and the next run finishes the journal step before
   marking it `deleted`.
5. Retention never deletes archive files. Archives are the only copy of the
   deleted evidence; include `archive_dir` in the host's backups.

Weekly settlement, nightly reconcile, payout claims, earnings, and the billing
mirror keep working on archived requests:

- Tombstones keep archived credits payable and verified.
- Archived verdict counts feed reward unlock and the unranged receipt
  summaries.
- Ranged receipt diagnostics and the admin verdict counters count hot rows
  only.
- A settlement-finality lookup for an archived request returns the finality
  stored when it was deleted (`settlement_evidence_archived_finality`), so a
  reservation the gateway still holds can settle. With finality retention on
  (§8b), that row leaves after its window and the lookup then answers not
  found. A receipt lookup returns not found.

## 4. Reclaiming space: auto_vacuum

Deleted pages go to the freelist. `PRAGMA incremental_vacuum` returns them to
the filesystem only when the database is in `auto_vacuum = INCREMENTAL` mode.
The `vacuum` entries in the report show `auto_vacuum_mode`, the freelist
before and after, `needs_one_time_conversion`, and `skipped` with the reason
no step ran. On an `auto_vacuum = NONE` database the step is skipped and the
coordinator logs `auto_vacuum=none incremental_vacuum=skipped` for that
file. The job never runs a full `VACUUM`. Free pages are reused by new writes either way, so the file stops
growing even without the conversion.

The one-time conversion rewrites the whole file and needs the coordinator
stopped, so it waits for the drain (`backlog_drained=true`). It runs through
the ops entry point, never by hand. The entry point reads the three files'
`auto_vacuum` mode and the last retention lap read-only. It refuses until
the drain signal holds, states the downtime first, and takes the live-ops
lock and the three Pearl locks (updater, deploy, deploy-operation). It
checks free space on the database filesystem for three times the files'
size (a backup copy, VACUUM's temporary copy, which it keeps there with
`SQLITE_TMPDIR`, and the WAL), then stops the coordinator. It runs `PRAGMA quick_check` on the
coordinator database, its `.route-snapshots` journal, and the audit database
(`coordinator-audit.db` in the same directory) and refuses, starting the
coordinator again, if any fails. It then takes a fresh
`VACUUM INTO` backup next to each file (`<file>.pre-incremental-<UTC stamp>`,
named in the output). It runs `PRAGMA auto_vacuum = INCREMENTAL; VACUUM;` on
each file with the SQLite 3.53.2 CLI from `ops/station-updater`, runs
`quick_check` again, and starts the coordinator. If `quick_check` fails after
the VACUUM, it leaves the coordinator stopped and names the backup to
restore. Remove the backups once the coordinator has run cleanly on the
converted files. Read
`docs/runbooks/pearl-coordinator-rollout.md` and state the downtime to the
operator before the run step:

```bash
PEARL_RUNTIME_TASK=retention-vacuum-conversion PEARL_COORDINATOR_DB=<db-path> \
  scripts/ops/station-runtime.sh status
PEARL_RUNTIME_TASK=retention-vacuum-conversion PEARL_COORDINATOR_DB=<db-path> \
  MACPROVIDER_OPS_OWNER=<label> scripts/ops/station-runtime.sh next --run
```

The downtime is about as long as the backup step measured in
`ops/runbooks/pearl-release-updater.md`, in proportion to the remaining
size. After the conversion, `status` reports the task done and the next
retention report shows `auto_vacuum_mode: incremental`.

## 5. Restore and rederive

Each archive is self-contained. It holds every column of every archived
evidence row. It also holds reference copies of the request's ledger credits,
operator credits, payout rows, provider identity snapshots, and config
snapshots. Run these against the archive in `archive_dir` or a copy of it:

```bash
coordinator-cli settlement-evidence-archive verify   --archive <file>.jsonl.gz
coordinator-cli settlement-evidence-archive rederive --archive <file>.jsonl.gz --credit-id <ledger_request_credits.id>
```

- `verify` re-checks the SHA-256, size, every line, and the row counts
  against the manifest.
- `rederive` reprices the credit:
  - from the archived closed, payable verdict's attempt-output usage (basis
    `receipt_bound_usage`), the same way the verified-receipt sync priced it;
  - or, for a legacy or observe credit, from its own ledger token fields
    (basis `ledger_tokens`).

  It exits non-zero unless the result equals the archived credit. Compare it
  with the hot `ledger_request_credits` row as well.

To find a credit's archive:

```sql
SELECT a.file_name, a.sha256
  FROM settlement_evidence_archived_credits c
  JOIN settlement_evidence_archives a ON a.id = c.archive_id
 WHERE c.request_credit_id = ?;
```

Re-inserting archived rows into the hot tables is not part of normal
operations and is not needed to rederive a credit. If an incident needs it,
restore into a scratch copy of the database, never into the live one.

## 6. Rollback

- To stop retention: set `billing.retention.enabled: false` and reload with
  SIGHUP. A run in progress stops deleting at the next batch boundary. Each
  batch either commits whole or not at all. The archive stays `exported`
  (or `offhost_verified`) and is resumed after re-enabling.
- Roll the coordinator forward only, once this release has started. On
  open it records billing compatibility contract 4 in `billing_compat_floor`
  (SPEC-022 R-15.9), and every deletion records it again. Older releases
  implement contract 3 or lower and refuse to open the database at startup
  (`billing: database requires a newer coordinator billing contract`). The
  guard exists because an older payable view has no tombstone branch: it
  would drop archived credits and void their payouts.
- An older release that opens the database again rebuilds the provider
  earnings cache in the background, as after any change of its triggers. The
  figures stay exact meanwhile, because an hour without a cached figure is read
  from the payable view.
- The updater needs no extra step. It already rejects a downgrade `--apply`.
  A rollback of the deploying transaction restores the pre-apply database
  snapshot, which is still at contract 3, together with the previous release.
  If that snapshot is skipped or refused, the older coordinator fails closed
  at startup and the rollback raises its critical alert. Roll forward to a
  retention-capable release. Check the floor with:

  ```sql
  SELECT contract, recorded_at_utc FROM billing_compat_floor;
  ```

  Never lower it by hand.
- Since SPEC-022 v0.4.5 the first deletion that tombstones an unsettled
  credit records contract 5 in the same transaction. A contract-4 release
  would neither settle such a credit through its tombstone nor skip it in the
  nightly reconcile, so it refuses the database from that commit on. Until
  the first such deletion (the first nightly run after the deploy), the
  previous release can still open the database.
- Tombstones (`settlement_evidence_archived_credits`) are permanent while
  their credit exists: a trigger refuses updates, and deletes except in the
  ledger rollup that deletes the credit (§8). A tombstoned credit's money
  columns are immutable (`trg_lrc_archived_money_immutable`), settled or not.
- Frozen finality rows are immutable. A trigger refuses deletes of rows whose
  evidence archive has no finality marker or that are at or after the
  finality horizon (§8b); only §8b's prune deletes them.

## 7. Hot footprint (SPEC-022 R-15.10)

These run without the nightly job and need no operator step:

- Drained, unpoisoned audit-outbox rows leave the money database
  `storage.settlement_receipt_audit_outbox_drained_retention_hours` (default
  24) after delivery. The audit database keeps its copy for
  `storage.audit_log_retention_days`. A lab journey whose validator reads
  outbox rows (the privacy-class journey) must extract the money database
  within that window.
- Route-snapshot journal rows leave
  `storage.route_snapshot_journal_mirrored_grace_minutes` (default 60) after
  mirroring, once the primary row is verified to hold the same digest and
  JSON. Rows that stay behind (unmirrored, or primary missing or different)
  are counted as `kept_rows` in the `route snapshot journal pruned mirrored
  rows` log line. The first runs after the deploy drain the existing backlog
  in bounded batches.
- New route snapshots store `route_snapshot_canonical_json` empty when it
  recomputes from `route_snapshot_json`; new verdicts store `{}` in
  `verifier_diagnostics_json`.
- The first startup on this release drops ten unused indexes
  (`DROP INDEX IF EXISTS`) in the money database, the journal, and the audit
  database. It runs once, inside the updater's startup window; it frees
  pages to the freelist and does not rebuild anything. A later rollback to a
  release from before this change recreates the indexes at its startup, which
  takes longer on a large database.

- The audit database (`coordinator-audit.db`) keeps
  `storage.audit_log_hot_days` (default 7) whole UTC days hot. A daily run at
  02:30 UTC writes older rows to `storage.audit_log_archive_dir` (default
  `audit-archive` next to the audit database) as
  `audit-log-<UTC stamp>-<nonce>.jsonl.gz` with a manifest, re-reads and
  verifies it, then deletes the rows in short batches (SPEC-002 R-7.10.2a).
  It refuses below the same free-space floor as this job. The log line is
  `audit log rotation finished` with `status`, `archived_rows`,
  `deleted_rows`, `kept_rows`, and `removed_archives`; `kept_rows` are rows
  that changed after export and are archived again by a later run. Archives
  whose last day is older than `storage.audit_log_retention_days` are
  removed. Rows leave the audit database only through a verified archive;
  the generic 90-day pruner no longer runs on it. The first runs after the
  deploy move the existing backlog in
  bounded archives (200,000 rows each, 15 minutes per run). Verify an archive
  from the file alone with
  `coordinator-cli audit-log-archive verify --archive <file>`. The audit file
  stops growing at once; it shrinks only after the one-time conversion in
  section 4, which includes it.
- Audit payloads written by this release name each field once
  (SPEC-022 R-11.1.2): the ingested event carries the attempt and receipt
  identity only, and verifier checks are reduced to `unmet_checks`.

## 8. Ledger rollup and the request_log window (SPEC-022 R-15.11, SPEC-005 §2.1b, §7.8)

These run without an operator step once the release is deployed.

- **Ledger rollup.** After each nightly retention run, the rollup walks
  payouts from a persisted cursor. A request rolls up when its evidence is
  archived and every credit settled into a `consumed` payout (or an abandoned
  `ready` one, section 8a) whose
  window is `billing.ledger_rollup.min_settlement_cycles` (default 5)
  completed windows old and older than the `request_log` window. Its credits,
  operator credits, provider identity snapshots, and tombstones go to a
  verified `ledger-rollup-*.jsonl.gz` archive in the retention archive
  directory. They are then replaced in short transactions by per-payout,
  per-hour, per-model rows in `ledger_settled_rollups`. Payout rows,
  settlement windows, quarantine resolutions, and frozen finality stay hot
  (frozen finality may later leave through §8b).
  A request skipped for a reason that can clear (evidence not archived yet,
  `request_log` rows still present, rows changed after export) is kept in
  `ledger_rollup_holds` and re-checked by every run, so the cursor never
  strands it. With the stats Postgres configured, a credit rolls up only
  after the stats billing mirror copied it (`billing_mirror_behind` holds;
  the coordinator reads `MAX(sqlite_lrc_id)` of the mirrored table through
  the stats rollup pool), and a watermark it cannot read stops the run with
  an error in the log line; check it after the first nightly run. The log line is
  `nightly ledger rollup finished`, with
  `rolled_requests`, `rolled_credits`, `kept_requests` (the run's skips), and
  `rollup_cursor`. The kill switch is
  `billing.ledger_rollup.enabled: false` plus SIGHUP. Verify a rollup archive
  from the file alone with
  `coordinator-cli ledger-rollup-archive verify --archive <file>`.
- **Rollback.** The first rollup transaction records billing contract 6. A
  release from before it refuses the database from then on: it would not add
  the rollup rows to payable totals and would void a ready payout whose
  credits rolled up.
- **`request_log` window.** `storage.request_log_retention_days` defaults to
  14 (it must exceed `settlement.nightly_reconcile_window_days`). Check the
  live `coordinator.yaml`: a value pinned to 90 there keeps the old window
  until it is changed. Rows with an account leave only through the wholesale
  fold into `wholesale_usage_daily`, a whole request at a time, so D1a
  statements keep their totals. Pruning runs off the startup path in hourly
  passes of at most five minutes. The first passes after lowering the window
  drain the backlog over several hours, which is why a large backlog does
  not delay startup. The admin reconcile refuses a range that starts before
  the window, because its buyer side is gone.

## 8a. Abandoned-payout rollup (SPEC-022 R-15.11a, off by default)

A `ready` payout that is never sent keeps its credits hot without a limit
and pins the rollup cursor. This is the usual case when the provider never
registered a payout address. The run report shows it:
`skipped_ready_payouts` and `skipped_ready_credits` on the
`nightly ledger rollup finished` line, with `rollup_cursor` not moving.

The rule rolls such credits up without moving any money:

- **Condition.** The payout's window ended at least
  `billing.ledger_rollup.abandoned_payouts.after_days` ago (default 180, at
  least 120). Its provider has no payout address the runner can send to
  (`base-mainnet`, `payout_allowed = 1`, registered against the current hot
  wallet). There is no live or broadcast attempt, no `payout_source_checks`
  row, no held compute-integrity hold of the provider from before the window
  end, no card-funded source credit (released or not), and the payout's
  sources pass the runner's source check. The delete transaction checks this
  again.
- **Who it catches.** It matches addresses as the runner does, so a
  provider whose only address is blocked (`payout_allowed = 0`) counts as
  having none. After a hot-wallet change, every address registered against
  the old wallet counts as none, so 180 days later those payouts can roll
  up too. `max_payouts_per_run` bounds each run, and each payout stays
  payable once its provider registers again.
- **Stuck rows.** If a credit still hot in a partly rolled-up payout later
  stops being payable or goes on hold, the runner records a failed source
  check and pages. The row cannot be voided, and no tool releases part of
  it. Treat it like a ready row rolled up before v0.4.25.
- **Effect.** The payout stays `ready` with its totals and is listed in
  `ledger_rollup_abandoned_payouts`, the unclaimed-liability record. When the
  provider registers an address, the runner sends the payout in full. It can
  no longer be voided (`sources_rolled_up`). There is no forfeit tool.
- **Compat.** The first such rollup records billing contract 22. From then
  on a release from before this one refuses to start: roll forward only.
  Until then the switch can be turned on and off and the release rolled back
  freely.
- **Before enabling.** Build `idx_lrc_settlement_request` in a quiet window
  with `coordinator migrate-indexes --ledger-indexes`. The build holds the
  writer lock for one read of `ledger_request_credits`. Without the index the
  rule refuses to run (`abandoned_policy: refused_no_settlement_index`),
  because its payout-wide check runs under the writer lock.
- **Enable.** Set `billing.ledger_rollup.abandoned_payouts.enabled: true` and
  send SIGHUP. `max_payouts_per_run` (default 200) bounds one run (a payout
  walked and admitted counts once even if its requests are kept; the cursor
  passes it, so later runs reach the next payouts), and the
  retention batch size, pause, run budget and disk floor apply. Turning it
  off with SIGHUP stops it at the next batch.
- **Report fields.** `abandoned_policy` is `on`, `off`,
  `refused_no_hot_wallet`, `refused_no_payout_schema` or
  `refused_no_settlement_index`. The other fields are
  `abandoned_payouts`, `abandoned_deferred_payouts`,
  `abandoned_rolled_requests`, `abandoned_marked_payouts`, and
  `kept_reasons` (for example `abandoned_payout_address_usable` or
  `evidence_not_archived:retention_hold:<reason>`).

Read-only check of the unclaimed liability still owed:

```sql
SELECT COUNT(*), COALESCE(SUM(p.provider_credits), 0)
  FROM ledger_rollup_abandoned_payouts a
  JOIN ledger_payout_ready p ON p.id = a.payout_id
 WHERE p.status = 'ready';
```

## 8b. Finality retention (SPEC-022 R-15.12, off by default)

Every archived request keeps one frozen finality row per account scope in
`settlement_evidence_archived_finality`, and nothing else removes them. A
row only answers a gateway hold that still waits for the request's
finality. A bound lookup already stops reaching it once the request's
`request_log` rows are pruned. This stage moves old rows to a verified
archive and deletes them. It never touches tombstones.

- **Window.** `billing.finality_retention.retention_days` (default 90). The
  floor is the largest of 35 days, `storage.request_log_retention_days` + 8,
  and `gateway_hold_horizon_hours` in days. Config below the floor is
  refused at load, and the run refuses it too (`refused_below_floor`).
- **Gateway horizon.** Keep `gateway_hold_horizon_hours` (default 48) at
  least the gateway's `quotas.reservation_max_age_hours` +
  `quotas.stale_settlement_hold_grace_hours`. Check the live gateway config
  before enabling; the coordinator cannot read it.
- **Steps.** Each nightly run, after the ledger rollup, does these steps in
  order. Each step resumes after a restart or a stop.
  1. Export the rows past the window whose evidence archive is `deleted` to
     `settlement-finality-*.jsonl.gz` in the retention archive directory.
  2. Re-read the file and run the off-host verify command, if set.
  3. Mark the file: write a marker row per evidence archive and raise
     `finality_pruned_before_utc`.
  4. Delete the rows by primary key in paced transactions.
- **Walk.** The walk stops at the first younger row, at a row whose
  evidence archive is still pending, at a row whose request still has a
  `request_log` row, and before the table's highest rowid. It keeps for good
  a row whose evidence archive failed (`kept_rows`). Its cursor starts again
  from 0 after any schema change, which includes every restart
  (`cursor_reset=true`); that only re-reads rows still present.
- **Failures.** A file that fails before it is marked has deleted nothing:
  it is marked `failed` and the next run exports its rows again. A marked
  (`verified`) file that fails later stays `verified` with `last_error` set,
  and each run reports `refused_archive_invalid`. It may already have
  deleted rows and then holds their only local copy: **never delete it**.
  Restore it from the off-host copy (or fix the archive directory) and the
  next run resumes it.
- **Space.** The stage frees pages but runs no vacuum. The nightly evidence
  retention vacuum and the routed retention vacuum return them.
- **Compat.** The first deletion records billing contract 23. From then on a
  release from before this one refuses to start: roll forward only.
- **Startup.** The release creates three small, empty tables (with one
  index on the empty archive table) and recreates `trg_seaf_no_delete` once,
  with a WHEN clause, on its first start. It builds no index on an existing
  table and moves no rows.
- **Enable.** Set `billing.finality_retention.enabled: true` and send
  SIGHUP. `max_rows_per_archive` (default 100000) bounds one file and
  `run_budget_minutes` (default 60) one run. The retention archive
  directory, free-space floor, off-host verify command, batch size and pause
  apply. Turning it off with SIGHUP stops it at the next step or transaction.
- **Off-host copy.** Configure `billing.retention.offhost_verify_command`
  before enabling: otherwise the only copy of a pruned row is the local file.
- **Report.** When enabled, the `nightly finality retention finished` line
  gives `status` (`nothing_due`, `pruned`, `run_budget_spent`, `disabled`,
  `refused_below_floor`, `refused_archive_disk_low`,
  `refused_archive_invalid`, `refused_offhost_unverified`). It also gives
  `floor_days`, `archives`, `pruned_archives`, `exported_rows`, `kept_rows`,
  `pruned_rows`, `skipped_rows`, `export_cursor`, `caught_up`, and
  `finality_pruned_before_utc`.
- **Verify a file.** `coordinator-cli settlement-finality-archive verify
  --archive <file>`.

Read-only checks:

```sql
SELECT status, COUNT(*), SUM(row_count), SUM(pruned_rows)
  FROM settlement_finality_archives GROUP BY status;
SELECT export_cursor_rowid, finality_pruned_before_utc
  FROM settlement_finality_retention_state;
SELECT contract FROM billing_compat_floor;
```

If `caught_up` stays true with `nothing_due` while old rows remain, the
walk may be waiting on a row whose request still has a `request_log` row
(the request_log pruner is behind). Find it read-only:

```sql
SELECT f.rowid, f.archived_at_utc
  FROM settlement_evidence_archived_finality f
 WHERE f.rowid > (SELECT export_cursor_rowid
                    FROM settlement_finality_retention_state WHERE id = 1)
   AND EXISTS (SELECT 1 FROM request_log rl WHERE rl.request_id = f.request_id)
 ORDER BY f.rowid LIMIT 1;
```

## 8c. Terminal holds (SPEC-022 R-15.2 v0.4.29 and R-15.13, off by default)

Some holds never clear, so those requests stay hot for good. Two switches
under `billing.retention.terminal_holds` archive them once every credit and
verdict is older than `after_days` (default 90):

- **`payable_enabled`.** A request whose credits are all settled into a
  `ready` or `consumed` payout, held only as `verdict_quarantined`,
  `settlement_scope_unresolved` or `settlement_finality_open`, goes through
  the normal archive of this runbook. Its credits are tombstoned and stay
  payable exactly as before. Only the finality of scopes that closed is
  frozen. Unsettled credits are never taken this way. The first deletion
  that needed the waiver records billing compat contract 24: roll forward
  only after that. The ledger rollup then
  sees these requests as archived; a `ready` payout still needs §8a to roll
  up.
- **`unpayable_enabled`.** A stage of the same nightly run, after the main
  lap, walks the holds held as `credit_quarantined` or `credit_not_payable`.
  It archives a request only when every credit can never be paid: an
  unresolved quarantine (no resolution; counted as abandoned once
  `after_days` have passed since the quarantine was applied) or a
  `force_void` whose correction window closed, or an enforce credit whose
  attempt has closed verdicts, none `verified`. A held compute-integrity
  hold of the provider, a force-credited credit, any settled or
  qualified credit, a card-funded credit not voided (an open review),
  an open or pending verdict, an undelivered outbox row, an open journal row,
  a relay-blind attempt, and the provider's first verified verdict all keep
  the request hot. The stage writes its own files
  (`settlement-evidence-unpayable-*.jsonl.gz`, `kind = 'unpayable'` in
  `settlement_evidence_archives`), verifies them and runs the off-host command
  like the main archive, then writes one marker per credit in
  `settlement_evidence_archived_unpayable_credits` and deletes the evidence
  and the hold. The first deletion records billing compat contract 24: roll
  forward only after that.
- **Markers are not tombstones.** They never make a credit payable.
  Triggers refuse a tombstone for a marked credit, a change of its money
  columns, `settled = 1`, a payout id, or leaving quarantine. A force-credit
  of a marked credit answers 422 `evidence_archived_unpayable`; force-void
  still works.
- **Floor.** `after_days` must be at least the largest of 60 days, the
  verdict-close grace plus the reconcile horizon, the force-credit hold
  window, and `storage.request_log_retention_days` + 7. Config below it is
  refused at load, and the run refuses it (`refused_below_floor`).
- **Kill switch.** Turn either switch off and send SIGHUP. The change applies
  at the next delete batch; a cut-short never-payable archive stays pending
  and resumes once the switch is back on. The main lap never resumes it.
  While it is pending, finality retention (§8b) waits behind its rows, and
  every run's report names it as `pending_archive_id`: turn the switch back
  on to finish it. Raising `after_days` by SIGHUP applies at the next delete
  batch; lowering it waits for the next run.
- **Preview before enabling.** `GET
  /admin/ledger/settlement-evidence-retention?stage=unpayable&after=0&limit=20000`
  (operator bearer) evaluates the stage read-only, on or off, and reports
  `eligible_requests`, `eligible_credits` by marker reason, skip counts and
  `holds_cursor`; pass that cursor as `after` to page on.
- **Order and budget.** The stage runs after the main lap, in the same run
  budget. Enable `payable_enabled` first and let the main backlog drain; a
  run whose budget the main lap spends reports the stage as
  `run_budget_spent`.
- **Rollback.** Contract 24 refuses a binary without this release once a
  marker exists or a waived payable request was deleted. Before that, a rolled-back binary that resumes a pending
  `unpayable` archive deletes nothing (it holds every request) and may mark
  it `deleted`; the requests it skipped stay hot and are walked again.
- **Startup.** The release adds the `kind` column (default `payable`) to
  `settlement_evidence_archives` and a cursor column to the retention state,
  creates the empty marker table with one index, and adds six triggers (on
  the marker table, the tombstone table, `ledger_quarantine_resolutions`
  and `ledger_request_credits`). No index build on an existing table, no
  backfill.
- **Report.** The stage logs `nightly never-payable evidence archive
  finished` with `status` (`off`, `nothing_eligible`, `deleted`,
  `run_budget_spent`, `disabled`, `refused_below_floor`,
  `refused_archive_disk_low`, `refused_archive_invalid`,
  `refused_offhost_unverified`), `cutoff_utc`, `floor_days`,
  `eligible_requests`, `deleted_requests`, `archives`, `skipped_requests`,
  `holds_cursor`, `walk_completed`, `stop_reason` and `pending_archive_id`.
  The run report carries it as `unpayable`.
- **Verify a file.** `coordinator-cli settlement-evidence-archive verify
  --archive <file>` works on these files. `rederive` refuses their credits.

Read-only checks:

```sql
SELECT kind, status, COUNT(*), SUM(request_count), SUM(deleted_requests)
  FROM settlement_evidence_archives GROUP BY kind, status;
SELECT reason, COUNT(*) FROM settlement_evidence_archived_unpayable_credits GROUP BY reason;
SELECT reason, COUNT(*) FROM settlement_evidence_retention_holds GROUP BY reason;
SELECT contract FROM billing_compat_floor;
```

## Done criteria

Issue #1793 counts as done when both of these hold:

- the live hot-database size stays flat across two weekly settlements while
  retention runs nightly;
- a sampled settled credit rederives from its archive.

Record the before and after `coordinator.db` sizes and the report JSON in the
issue.
