# One-time encrypted gateway.db import into the TEE staging CVM

This runbook seeds the TEE staging gateway with a copy of the production
`gateway.db`, once. The copy travels encrypted. The CVM decrypts it, checks
it, locks the public API, and records which database it imported in the TEE
measurement before the gateway first starts.

It uses three modes of the gateway binary:

| Mode | Runs on | Effect |
|---|---|---|
| `gateway -journal-status <dir>` | operator, next to production | Read-only. Prints the unsealed and quarantined settlement-journal counts. Exit 0 only when both are 0 (and no line is unreadable), otherwise 3. |
| `gateway -export-db <src.db> -export-out <file>` | operator, next to production | Takes an online snapshot of `<src.db>` (never writes it), encrypts it under a fresh random key, writes `<file>`, and prints `DB_IMPORT_KEY` and `DB_IMPORT_SHA256`. |
| `gateway -config <gateway.yaml> -import-db` | CVM, one-shot, before the gateway | Downloads, decrypts and verifies the ciphertext, checks the database, locks the kill switch, emits a runtime event, then installs `gateway.db`. |

The compose wiring of `-import-db` (a one-shot service that the gateway
depends on, the three env names, the guest-agent socket mount) ships in a
separate change together with an image repin. Until then the pinned image does
not have these modes.

## What moves with the database

Everything in `gateway.db` moves: accounts, API key hashes, usage, wallet
sessions, the runtime config, and the IP-related rows (per-IP issuance
reservations in `public_issuance_events`, demo client IPs in
`demo_session_events`, OAuth state client IPs, wallet replay metadata IPs).
Treat the staging volume as holding production personal data from the moment
of import. Nothing outside `gateway.db` moves: no settlement journal, no
instance lock files.

## Pre-checks (both cases)

1. Every production settlement journal is empty. Run the check on the legacy
   directory and on both blue/green directories (`settlement-journal`,
   `settlement-journal-blue`, `settlement-journal-green` next to the
   production database):

   ```
   gateway -journal-status <data-dir>/settlement-journal
   gateway -journal-status <data-dir>/settlement-journal-blue
   gateway -journal-status <data-dir>/settlement-journal-green
   ```

   All three must exit 0 and print `unsealed=0 quarantined=0` (an absent
   directory prints `absent` and counts as empty). The check never takes an
   instance lock and never writes, so it is safe next to a running gateway.
   Unsealed or quarantined effects are money that has not reached
   `gateway.db`; importing now would leave them behind.

2. No in-flight rows. The import enforces this itself and refuses the
   database otherwise, but check first to avoid a wasted transfer:
   - no `quota_reservations` row with `status = 'active'` (this includes
     open settlement holds, `settlement_hold = 1`);
   - no `concurrency_reservations` row with `status = 'active'`;
   - no `settlement_fallback_candidates` row whose reservation is still
     active;
   - no `wallet_session_reservations` row with `status = 'active'`.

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
- The plaintext snapshot lives in a private temp directory and is removed on
  every exit path, including Ctrl-C. Only a hard kill can leave it behind;
  then delete the `malibu-db-export-*` temp directory by hand.
- Upload `gateway.db.enc` to a private object store and create a pre-signed
  GET URL that expires soon (hours, not days). The ciphertext is useless
  without the key, but keep it private anyway.
- Delete the object as soon as the import has been verified.

## Deploying the import

1. Set three encrypted env values on the CVM:
   - `DB_IMPORT_URL`: the pre-signed https URL;
   - `DB_IMPORT_KEY`: from `-export-db`;
   - `DB_IMPORT_SHA256`: from `-export-db`.

   All three or none: a partial set fails the import step and the gateway
   does not start. `DB_IMPORT_EVENT_SOCKET` (the guest-agent socket) is set
   by the compose file, not by the operator.
2. The gateway data volume must be new and empty. The import refuses a volume
   that holds anything except its own leftover temp files: a settlement
   journal, lock files, `-wal`/`-shm` files or any other entry stop it. If
   `gateway.db` already exists it refuses to import over it, unless that
   exact import (same sha256) was already applied, in which case it exits 0.
3. Deploy. The import step:
   1. downloads over https only (TLS 1.2+, system roots, no proxy, at most 3
      https-only redirects, every connection to a public address only:
      loopback, private, link-local, CGNAT, metadata and similar ranges are
      refused after DNS resolution), with a 30 minute overall timeout and an
      8 GiB size cap (`-import-timeout`, `-import-max-bytes`);
   2. stream-decrypts into a 0600 temp file in the data volume after
      checking free space, rejecting any tampered, reordered, truncated or
      extended ciphertext;
   3. checks the plaintext sha256 against both the ciphertext header and
      `DB_IMPORT_SHA256` (an older ciphertext cannot be replayed);
   4. opens the database read-only and immutable, requires
      `PRAGMA integrity_check` = `ok`, applies the gateway's schema-version
      gate (a database newer than the binary is refused), and refuses any
      in-flight state;
   5. locks the kill switch (below);
   6. emits the runtime event `malibu-db-import`;
   7. writes the marker `.db-import.json` and renames the temp file to
      `gateway.db`.

   Any failure removes the temp files, exits nonzero, and the gateway does
   not start. Error messages never contain the key, the URL path or query,
   or database content.

## Verifying

- The import step's log ends with `import-db: imported`.
- The data volume holds `.db-import.json` with the expected `sha256`, the
  schema version, the plaintext byte count and the import time. It holds no
  URL and no key.
- The CVM event log has a runtime event `malibu-db-import` whose payload is
  the 32-byte sha256 (shown as the same 64 hex characters as
  `DB_IMPORT_SHA256`), and replaying the event log reproduces RTMR3 in the
  quote. If the import step was interrupted and rerun, the same event can
  appear more than once with the same payload; that is expected. Any other
  payload means a different database was imported.
- The kill switch reports all public APIs blocked, demo-only on and instant
  signup off.

## After the import: clear the env

1. Remove `DB_IMPORT_URL`, `DB_IMPORT_KEY` and `DB_IMPORT_SHA256` from the
   CVM's encrypted env and redeploy. With no import env and an existing
   `gateway.db`, the import step exits 0 and the gateway starts normally.
   (Leaving them set is also safe: the marker matches and the step exits 0
   without downloading, but the key should not outlive its use.)
2. Delete the ciphertext object.

## Kill switch

Production's database may carry an open runtime kill switch, and a stored
kill switch with a nonzero `updated_at` overrides the measured config when
the gateway starts. So the import writes, through the store's own
`SetKillSwitch`:

- `all_public_api` blocked;
- `demo_only` on;
- `instant_signup_off` on;
- `updated_at` = the import time.

The staging gateway therefore comes up closed whatever the imported database
said. Only an explicit cutover step, through the authenticated kill-switch
admin endpoint, may lift it. Lifting it is part of the cutover decision, not
of the import.

## Crash behaviour

| Interrupted after | On disk | Next run |
|---|---|---|
| any point before the event | temp files only | removes them, imports again |
| the event, before the marker | temp files only, one event in RTMR3 | imports again, emits a second identical event |
| the marker, before the rename | marker + temp file, no `gateway.db` | the marker alone does not count as a database: removes both, imports again |
| the rename | `gateway.db` + marker | marker matches: exits 0 |

The event is emitted before the rename, so a failed emission never leaves an
unmeasured `gateway.db` in place.

## Rollback

- Before cutover: production was never changed (rehearsal) or only stopped
  (real cutover). Restart production. Destroy the staging volume if the
  import must be redone; a new export needs a new key and sha.
- After the gateway in the CVM has served traffic: the CVM database has
  diverged. Do not copy it back over production without a separate,
  reviewed reconciliation.
- Destroying the staging CVM and its volume removes the imported personal
  data; do that when staging no longer needs it.
