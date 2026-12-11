# One-time encrypted gateway.db import into the TEE staging CVM

This runbook seeds the TEE staging gateway with a copy of the production
`gateway.db`, once. The copy travels encrypted. The CVM decrypts it, checks
it, locks the public API, and records which database it imported in the TEE
measurement before the gateway first starts, and again on every later boot.

It uses three modes of the gateway binary:

| Mode | Runs on | Effect |
|---|---|---|
| `gateway -journal-status <dir>` | operator, next to production | Read-only. Prints the settlement-journal counts. Exit 0 only when nothing is unsealed, quarantined, unreadable or torn; otherwise 3. |
| `gateway -export-db <src.db> -export-out <file> [-export-tmp <dir>]` | operator, next to production | Takes a consistent online snapshot of `<src.db>` (never writes its pages), encrypts it under a fresh random key, writes `<file>`, and prints `DB_IMPORT_KEY` and `DB_IMPORT_SHA256`. |
| `gateway -config <gateway.yaml> -import-db` | CVM, one-shot, before the gateway, on every boot | Imports when configured and the volume is empty; on every boot re-emits the import event for an imported database. |

`docker-compose.staging.yaml` runs `-import-db` as the one-shot service
`db-import` on every boot, on the same pinned gateway image. It gets no
gateway secrets, only the three optional `DB_IMPORT_*` values and the
literal socket path, and the gateway depends on it with
`service_completed_successfully`. A normal deploy leaves the three values
empty. `-import-db` reads only
`storage.db_path` (and `storage.driver`, which must be `sqlite`) from the
config and resolves none of its `env:` secrets, which is why `db-import`
needs no gateway secrets.

## What moves with the database

Everything in `gateway.db` moves: accounts, API key hashes, usage, wallet
sessions, the runtime config, and the IP-related rows (per-IP issuance
reservations in `public_issuance_events`, demo client IPs in
`demo_session_events`, OAuth state client IPs, wallet replay metadata IPs).
Treat the staging volume as holding production personal data from the moment
of import. Nothing outside `gateway.db` moves: no settlement journal, no
instance lock files.

## Pre-checks (both cases)

1. Every production settlement journal is clean. Run the check on the legacy
   directory and on both blue/green directories (`settlement-journal`,
   `settlement-journal-blue`, `settlement-journal-green` next to the
   production database):

   ```
   gateway -journal-status <data-dir>/settlement-journal
   gateway -journal-status <data-dir>/settlement-journal-blue
   gateway -journal-status <data-dir>/settlement-journal-green
   ```

   All three must exit 0 (an absent directory prints `absent` and counts as
   clean). The check never takes an instance lock and never writes, so it is
   safe next to a running gateway. Unsealed or quarantined effects are money
   that has not reached `gateway.db`; an unreadable line or a torn tail (a
   crash mid-append whose recovery has not run) may hide one.

2. No in-flight rows. The import enforces this itself and refuses the
   database otherwise, but check first to avoid a wasted transfer:
   - no `quota_reservations` row with `status = 'active'` (this includes
     open settlement holds, `settlement_hold = 1`);
   - no `concurrency_reservations` row with `status = 'active'`;
   - no `settlement_fallback_candidates` row whose reservation is still
     active;
   - no `wallet_session_reservations` row with `status` in `active`,
     `held` or `quarantined` (held and quarantined wallet reservations keep
     an open settlement hold);
   - no `wallet_session_replays` row with `state` in `claimed`,
     `dispatch_armed` or `dispatched`.

   Terminal `stale_held` reservations keep `settlement_hold = 1` by design;
   they are not in flight and do not block the import.

## Case 1: rehearsal (online export, production keeps serving)

Use this to prove the procedure. Production is not stopped, put on hold or
drained.

1. Run the pre-checks. On a busy gateway the in-flight check can fail
   because requests are always in flight; pick a quiet moment or accept
   that the rehearsal may be refused and retried.
2. Export while production runs:

   ```
   gateway -export-db <data-dir>/gateway.db -export-out <work-dir>/gateway.db.enc
   ```

   `-export-db` always reads through a normal read-only connection with
   `VACUUM INTO`. That runs in one read transaction, so against the live
   gateway it copies one consistent point-in-time state (uncheckpointed WAL
   writes included) without blocking the writer, and never writes the
   database's pages. It uses the gateway's existing `-wal`/`-shm` files.

## Case 2: real cutover (stop first; a separate operator decision)

Only for the actual move of production. This stops production and is decided
separately from any rehearsal.

1. Put buyers on hold and let in-flight requests finish.
2. Let the settlement reconciler and journal recovery finish; run the
   pre-checks until they pass.
3. Stop the gateway (every color), so no write can land after the snapshot.
4. Export with the same command as in case 1. On a stopped database the
   read-only open may leave empty `-wal`/`-shm` files next to it; the
   gateway reuses them when it next starts, and the database file itself is
   unchanged.

## Producing and hosting the ciphertext

- `-export-db` prints:

  ```
  DB_IMPORT_KEY=<base64 of 32 random bytes>
  DB_IMPORT_SHA256=<64 hex characters: sha256 of the plaintext snapshot>
  # plaintext_bytes=<n>
  ```

  The key is generated fresh on every run and printed only here; it is not
  logged anywhere. Copy both values straight into the CVM's encrypted env
  and do not store them elsewhere. A new export always needs the new key and
  sha.
- The plaintext snapshot lives in a 0700 `malibu-db-export-*` directory
  inside `-export-tmp`, which defaults to the source database's own
  directory (as private as the database, and on the same disk). That
  directory must be owned by the exporting user and not group- or
  world-writable; a shared temp directory (the system temp dir, `/tmp`,
  `/var/tmp`, `/dev/shm`) is always refused. When the operator runs the
  export as a different user than the one owning the data directory, pass
  `-export-tmp` with a private directory that user owns. Before copying,
  the export checks free space: the snapshot needs the database plus its
  `-wal`, the ciphertext needs that plus the encryption overhead, each plus
  10%. When `-export-tmp` and `-export-out` are on the same filesystem, both
  must fit there at once. The snapshot is removed on every
  exit path, including Ctrl-C, SIGTERM and SIGHUP (a dropped session).
  SIGKILL, SIGQUIT, an out-of-memory kill, a power loss or a host crash can
  leave it behind; after any of these, delete the `malibu-db-export-*`
  directory by hand.
- Upload `gateway.db.enc` to a private object store and create a pre-signed
  GET URL that expires soon (hours, not days). The ciphertext is useless
  without the key, but keep it private anyway.
- Delete the object as soon as the import has been verified.

## Deploying the import

1. Fill in the three encrypted env values on the CVM (the names are
   already in the env file with empty values; README "Required
   environment"):
   - `DB_IMPORT_URL`: the pre-signed https URL;
   - `DB_IMPORT_KEY`: from `-export-db`;
   - `DB_IMPORT_SHA256`: from `-export-db`.

   All three or none: a partial set fails the import step and the gateway
   does not start. The import must be measured: with the three values set,
   `DB_IMPORT_EVENT_SOCKET` (the guest-agent socket) must be set too, or
   the step fails. Its value must come from the compose file as a literal,
   so it is part of the measured compose; it must never be set through the
   encrypted env, which is not measured.
2. The gateway data volume must be new and empty, and its filesystem must
   support hard links (install uses link(2); the step probes this before
   downloading anything and fails with a clear message otherwise). The
   import refuses a volume that holds anything except `lost+found` (after
   removing its own leftovers, below): a settlement journal, lock files, `-wal`/`-shm` files
   or any other entry stop it. If `gateway.db` already exists it never
   imports over it; it exits 0 only if that database itself carries this
   import's sha256 (see "Import identity").
3. Deploy. The import step:
   1. downloads over https only (TLS 1.2+, system roots, no proxy, at most 3
      https-only redirects, every connection to a public address only:
      loopback, private, link-local, CGNAT, metadata, IPv4-embedding IPv6
      and similar ranges are refused after DNS resolution), with a 30 minute
      overall timeout and an 8 GiB size cap (`-import-timeout`,
      `-import-max-bytes`);
   2. stream-decrypts into a 0600 temp file in the data volume after
      checking the header length against the cap and free space, rejecting
      any tampered, reordered, truncated or extended ciphertext;
   3. checks the plaintext sha256 against both the ciphertext header and
      `DB_IMPORT_SHA256` (an older ciphertext cannot be replayed);
   4. opens the database read-only and immutable, requires
      `PRAGMA integrity_check` = `ok`, applies the gateway's schema-version
      gate (a database newer than the binary is refused), and refuses any
      in-flight state (pre-check 2);
   5. locks the database (below) and writes the import record into it;
   6. emits the runtime event `malibu-db-import`;
   7. writes the informational marker `.db-import.json`, then installs the
      file as `gateway.db` with link-then-unlink, which can never replace
      an existing `gateway.db`; it also refuses if a `gateway.db`, `-wal` or
      `-shm` appeared meanwhile.

   Any failure removes the temp files, exits nonzero, and the gateway does
   not start. Error messages never contain the key, the URL path or query,
   or database content.

The import step does not take the gateway's instance lock. That lock lives
in the settlement-journal directory, so taking it would create that
directory in the volume, and a failed attempt would then fail the
empty-volume rule on every retry. The protection it would give comes from
elsewhere: the step only writes when no `gateway.db` exists, the gateway
service starts only after the step exits 0, and install never replaces an
existing file.

## Import identity

The import record (sha256, schema version, plaintext bytes, import time) is
a `runtime_config` row named `db_import` inside `gateway.db`, written in the
same lockdown pass. "Already imported" is decided from that row only, so it
cannot outlive or be separated from the database it describes. The
`.db-import.json` file next to the database is an informational copy that
nothing decides from. Whenever `gateway.db` is absent, the step removes its
own temp files and that marker first, whatever the env says.

## Measurement on every boot

RTMR3 starts empty on every boot. So on every boot where `gateway.db`
exists and carries an import record, the step emits `malibu-db-import`
again with the recorded sha256. If `DB_IMPORT_EVENT_SOCKET` is not set, or
the emission fails, the step fails and the gateway does not start ("imported
database requires the measurement socket"; fail closed). A database without
an import record needs no socket, and nothing is emitted for it even when
the socket is set.

If the guest-agent socket is unavailable (the socket mount is missing, the
agent is down, or `DB_IMPORT_EVENT_SOCKET` was dropped from the compose),
the imported database refuses to boot and the gateway stays down. That is
deliberate: serving from an imported database without its measurement
would let a verifier mistake it for a fresh one. Recovery:

1. Check the CVM's container status: `db-import` exited nonzero and the
   gateway is not running (or restarting with exit code 4, see "Per-boot
   proof").
2. Restore the socket: fix the compose (the literal
   `DB_IMPORT_EVENT_SOCKET` value and the socket mount) and redeploy, or
   restart the CVM if the agent itself failed. The data volume is untouched
   by the failed boot, so nothing needs repair.
3. If the socket cannot be restored, do not work around the check. Either
   keep the gateway down, or destroy the volume and start over (a fresh
   empty volume without the import env needs no socket; redoing the import
   needs a new export).

## Per-boot proof

The proof check is unconditional in the gateway binary: it refuses any
database that carries the import record until `db-import` has written the
proof for the current boot. It never affects a database without the record.
Because the compose wiring and the image that contains this check ship
together, an imported database is never booted without the import step.
dstack keeps `/var/lib/docker` on the data disk. After
an unclean shutdown (a crash or a power loss), dockerd restarts the gateway
itself
(`restart: unless-stopped`) before compose runs `db-import`, so the
compose ordering would not stop an imported database from being served
before this boot's measurement. So:

- On every successful run where `gateway.db` carries an import record (the
  first import and every later boot), `-import-db` writes `.db-import-boot`
  next to `gateway.db`: the kernel boot id
  (`/proc/sys/kernel/random/boot_id`) and the import sha256, written
  atomically. It writes the file only after the event emission (and, on
  later boots, the kill-switch check) succeeded. For a database without an
  import record it writes nothing.
- At startup, right after opening the database and before it opens the
  settlement journal, builds the router or listens, the gateway reads the
  import record. If the database carries one, or the lookup fails, the
  gateway starts only if `.db-import-boot` exists, holds the current boot
  id, and holds the record's sha256. Otherwise it exits with code 4.
  Under `restart: unless-stopped` it keeps retrying, and starts once
  `db-import` has run on this boot. A database without the record needs no
  file; nothing changes for it.
- A failed record lookup is retried (3 attempts over about 2 s). If it
  still fails, the gateway exits with code 4 ("cannot determine whether the
  database was imported"), distinct from a missing or stale proof
  ("imported database not measured on this boot"). This is a deliberate
  fail-closed exit and applies to any database, including one that was
  never imported. It can only happen after repeated lookup errors right
  after a successful open and migrate of the same database.
- `gateway -check` runs the same gate, so it also exits with code 4 on an
  imported database without this boot's proof.
- Migrate runs before the gate (it is part of opening the database). That
  is harmless: the proof binds the import's input sha256 (the record), not
  the file's current bytes, and nothing is served before the gate passes.

The design assumes that `docker compose up` at boot starts the exited
one-shot `db-import` container again. The Compose reference says `up`
"Builds, (re)creates, starts, and attaches to containers for a service"
(docs.docker.com/reference/cli/docker/compose/up), but does not spell out
the case of an existing exited container with unchanged configuration.
It must be verified on the CVM, with a synthetic imported database, before
any real import. On an imported database the gateway exits with code 4
until `db-import` has run on the current boot, so a wrong assumption shows
as a gateway that never starts, not as an unmeasured one. A database
without the import record is not affected either way.

Recovery when the gateway keeps exiting with code 4: check the CVM's
container status for `db-import`. If it has not run on this boot, run the
compose (or restart the CVM). If it exited nonzero, follow the recovery
for a missing socket above.

## Verifying

- The CVM's container status shows `db-import` exited with code 0 and the
  gateway running.
- The kill switch reports all public APIs blocked, demo-only on and instant
  signup off.
- The capacity tier is production's tier capped at 2: 0, 1 or 2 stay as
  they were, 3 becomes 2. The import record (`original_capacity_tier`,
  `capacity_tier`) shows both.
- The CVM event log has a runtime event `malibu-db-import` whose payload is
  the 32-byte sha256 (shown as the same 64 hex characters as
  `DB_IMPORT_SHA256`), and replaying the event log reproduces RTMR3 in the
  quote. The same event can appear more than once in one boot with the same
  payload (a rerun after an interrupted import, a retried emission, or a
  reply lost after the agent extended RTMR3), on any boot. A verifier must
  accept N >= 1 identical `malibu-db-import` events; any event with a
  different payload means a different database was imported.
- `.db-import.json` shows the same sha256. It holds no URL and no key.

## After the import: clear the env

1. Blank `DB_IMPORT_URL`, `DB_IMPORT_KEY` and `DB_IMPORT_SHA256` in the
   CVM's encrypted env (keep the names with empty values: `allowed_envs`
   comes from the env file's keys and must keep all three) and redeploy. `DB_IMPORT_EVENT_SOCKET` stays set by
   the compose file: every boot re-measures the import, and an imported
   database refuses to boot without it. (Leaving the
   three set is also safe: the database's own record matches and the step
   exits 0 without downloading, but the key should not outlive its use.)
2. Delete the ciphertext object.

## Residual risk

- `db-import` holds the whole guest-agent socket API (quotes, key
  derivation, runtime events), as tee-router does, and has outbound
  network access for the download.
- It parses an operator-supplied SQLite file, but only after the AEAD
  authentication of the ciphertext and the `DB_IMPORT_SHA256` pin, so its
  input is trusted operator data, not attacker input.
- A future hardening could split the download from the parse (no socket in
  the networked step) or put a proxy in front of the socket that allows
  only `EmitEvent`.
- With `logging: driver: none`, a failed `db-import` shows only its exit
  code in the CVM's container status; there is no log to read.

## Kill switch and what can lift it

Production's database may carry an open runtime kill switch, and a stored
kill switch with a nonzero `updated_at` overrides the measured config when
the gateway starts. So the lockdown pass writes, through the store's own
`SetKillSwitch` and `SetCapacityTier`:

- `all_public_api` blocked, `demo_only` on, `instant_signup_off` on,
  `updated_at` = the import time;
- capacity tier = min(production tier, 2), with `updated_at` = the import
  time.

Keeping production's tier keeps its capacity policy (tier 1 or higher
closes signup, tier 2 or higher halves quotas). Capping it at 2 removes the
one automatic lift: `/admin/capacity-tier/evaluate` clears `all_public_api`
only when it de-escalates FROM tier 3. A de-escalation from 2 or 1 lowers
the tier but cannot lift the lockdown.

Resetting the tier's `updated_at` to the import time restarts both of its
clocks: the cooldown before evaluate may de-escalate
(`capacity.tier_cooldown_seconds`), and the 7-day clock after which a tier
1 whose signals still fire escalates to tier 2. Neither can lift the
lockdown.
Cutover implication: the staging gateway starts with production's capacity
restrictions (at most tier 2). Lifting the kill switch at cutover does not
lower the tier; the operator decides separately whether to let evaluate
de-escalate it or to keep it.

After that, exactly these authenticated admin actions (operator bearer key)
can lift any part of the lockdown:

1. `POST /admin/kill-switch`: sets any of the three values. This is the
   intended cutover step.
2. `POST /admin/capacity-signal` that escalates to tier 3 (a firing
   `monthly_cost` at or above the monthly budget, or a firing
   `provider_drop` of 2 or more), followed later by
   `POST /admin/capacity-tier/evaluate` once no signal fires and the tier
   cooldown has passed. That de-escalation from tier 3 clears
   `all_public_api` only; `demo_only` and `instant_signup_off` stay on.
   Capping the tier at 2 removes the case where production's own tier 3
   would let a single evaluate call lift it, but the two-step sequence
   above stays possible. Do not send capacity signals to the staging
   gateway before cutover.

Nothing lifts it automatically: no timer in the gateway calls these paths.

The measured staging config leaves `kill_switch.all_public_api` off, so the
staging endpoint serves tests before any import; `demo_only` and
`instant_signup_off` are on (see `docker-compose.staging.yaml`). An imported
database is closed by its stored kill switch, and the gateway fails closed
when it cannot use it:

- If the stored kill switch reads and has a valid `updated_at`, the gateway
  applies it, as before.
- Otherwise (a read error, a missing `kill_switch` row, or an `updated_at`
  that does not parse), the gateway checks for the `db_import` record. If
  the database carries it, or the record lookup itself fails, the gateway
  sets `all_public_api`, `demo_only` and `instant_signup_off` and logs at
  error level.
- If the database cleanly has no `db_import` record (a normal, non-imported
  database), the gateway keeps the config (and logs a warning on a read
  error). Production behaviour is unchanged.

Double failure: if the kill switch is unusable and the record lookup also
fails, the gateway cannot tell whether the database was imported, so it
locks every switch on any database, including one that was not imported.

As a second check, the import step reads the stored kill switch with the
gateway's own reader on every boot where `gateway.db` carries an import
record, and fails the boot ("read runtime kill switch") if the read errors,
the row is missing, or its `updated_at` does not parse. It does not check
the values: a lockdown lifted through `POST /admin/kill-switch` writes a
valid row and boots. Recovery is the same as for a missing socket: the
volume is untouched, so fix the cause or destroy the volume and start over.

## Crash behaviour

| Interrupted after | On disk | Next run |
|---|---|---|
| any point before the event | temp files only | removes them, imports again |
| the event, before the marker | temp files only, one event in RTMR3 | imports again, emits a second identical event |
| the marker, before install | marker + temp file, no `gateway.db` | removes both (with or without env), imports again if the env is still set |
| link, before unlink | `gateway.db` + a second name for it | keeps `gateway.db` (it carries its record), removes the temp name |
| install | `gateway.db` (+ marker) | the record matches: exits 0, re-emits the event (fails without the socket) |

The event is emitted before install, so a failed emission never leaves an
unmeasured `gateway.db` in place. If the env is cleared after a crash, the
leftovers are removed and the gateway starts with an empty database; setting
the env again is then refused, because that database carries no import
record.

## Rollback

- Before cutover: production was never changed (rehearsal) or only stopped
  (real cutover). Restart production. Destroy the staging volume if the
  import must be redone; a new export needs a new key and sha.
- After the gateway in the CVM has served traffic: the CVM database has
  diverged. Do not copy it back over production without a separate,
  reviewed reconciliation.
- Destroying the staging CVM and its volume removes the imported personal
  data; do that when staging no longer needs it.
