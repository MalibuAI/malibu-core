# Pearl zero-downtime deploys: blue/green gateway

The Pearl updater (`ops/station-updater/malibu-station-update`) has two
rollout paths.

| Path | When | Buyer impact |
| --- | --- | --- |
| **zero-downtime** | `PEARL_UPDATER_GATEWAY_LAYOUT=bluegreen`, runtime-only release, coordinator config unchanged, no `--snapshot`, and the schema is unchanged **or** (with `PEARL_UPDATER_COMPATIBLE_SCHEMA_ZERO_DOWNTIME=1`) listed as backward compatible (below) | no buyer hold; if the coordinator binary changed, a coordinator restart (see below) |
| **legacy cutover** | once, `--apply --cutover-bluegreen` (below) | no buyer hold; a refusal window on 127.0.0.1:9443 from the legacy stop until nginx binds (typically sub-second; a failed nginx reload is retried); legacy streams still running 40 s after its stop are cut; admits through the legacy gateway fail while the coordinator restarts |
| **full** | legacy layout, catalog-bound release, a schema change not covered above, or `--snapshot` | buyer hold + drain + stop-the-world, as before |

## How the zero-downtime path works

* Two template units, `macprovider-gateway@blue` and `macprovider-gateway@green`,
  listen on loopback-only ports set by `PEARL_UPDATER_GATEWAY_BLUE_LISTEN` and
  `PEARL_UPDATER_GATEWAY_GREEN_LISTEN` (required in this layout; two free
  ports 10000-65535). The stable nginx loopback listener
  (`gateway/dist/nginx-gateway-bluegreen.conf`) on `127.0.0.1:9443` forwards
  to the active color named in `/etc/nginx/macprovider/gateway-active-upstream.conf`.
* Each color runs its own copy of the installed gateway binary
  (`/opt/macprovider/gateway-<color>`), synced from `/opt/macprovider/gateway`
  only when that color starts. Installing a candidate never touches the
  serving color.
* A rollout: install changed files → restart the coordinator in place only if
  its binary changed → start the idle color, prove its health, version, and
  live binary → enable it at boot → rewrite the upstream, `nginx -t`,
  `systemctl reload nginx` (old workers finish their streams) → wait until
  `127.0.0.1:9443` answers with the candidate version → run the serving gates
  → commit → disable the previous color at boot and stop it with `--no-block`
  (it drains in-flight streams for up to 360 s; the serving color then adopts
  its settlement journal and reservations).
* A component this rollout did not restart is proven by binary inode, hash,
  and version only (it may have reloaded a newer config by SIGHUP since).
* Every rollout first converges the units on the published color: only that
  color is enabled at boot, and an unpublished color that is still `active`
  is stopped gracefully. A rollout then refuses while any other gateway unit
  is not settled `inactive`/`failed` (a draining color is `deactivating`).
* Rollback is a color swap: restore changed files, point the listener back at
  the previous color (still running until commit), make it the only boot
  color, stop the candidate gracefully, and restart the coordinator only if
  this rollout restarted it. `--reconcile` replays the same steps from the
  phase journal; after a reboot mid-rollout it also starts the coordinator
  and the previous color, which the transaction gate held back at boot (they
  loop in auto-restart until then). If the rollout had not changed anything
  yet, they come back through their own restart once the journal is cleared.

### Coordinator restart

A changed coordinator waits up to `PEARL_UPDATER_COORDINATOR_STOP_GRACE_S`
(default 20 s) for `requests_active` to reach zero, then restarts. Under
steady traffic that rarely happens, so expect the full grace and then:

* new admits fail or retry for the few seconds the coordinator is down (the
  gateway's coordinator client retries refused connections for about 3 s;
  the v1.8.336 legacy gateway serving during the cutover has no such retry,
  so its admits fail for the whole restart);
* streams relayed through the coordinator are cut and the buyer sees an
  error; their settlement re-drives from the gateway's settlement journal;
* providers reconnect.

A release that changes only the gateway does none of this.

### Unchanged components (optional)

`station-runtime-release.yml` can re-publish the previous signed coordinator
or gateway binary byte for byte when its source digest (Go toolchain, build
recipe, the release workflow file, and the git trees of the component and its
local modules) is unchanged (`scripts/station-component-reuse.py`); the
metadata then names the earlier `embedded_version`. It is off by default
(`reuse_unchanged_components`): a reused binary reports its earlier version on
`/healthz`, and `scripts/ops/station-runtime.sh` still expects both binaries
to report the release tag. Without reuse every release changes both binaries
(each embeds its tag), so the gateway swaps and the coordinator restarts.

## Backward-compatible schema changes

Every server source change changes `database_schema_fingerprint` (it hashes
all coordinator and gateway source), so "schema unchanged" alone would send
almost every release down the full path. The release workflow therefore
also signs `database_schema_compatible_from`: the fingerprints of the 20
newest earlier releases whose binaries keep working on this release's schema,
as found by `scripts/station-schema-compat.py`. That script is a reviewer
aid, not a proof: it reads Go source as text, so SQL reached through method
calls in other packages, callers more than one level up, `init()` functions
enabled by a new import, build tags, or reflection can escape it. The
guarantee rests on the operator's attestation below and the updater's
runtime check. What the script does:

* the static proof diffs the DDL of both commits, per file: new tables, new
  indexes, `ADD COLUMN` that is nullable or has a default, and column
  additions inside `CREATE TABLE` pass; dropped or renamed tables and
  columns, type or NOT NULL changes, new required columns, and raised
  version gates fail;
* it lints the **old** release's SQL on every changed table: `SELECT *`,
  positional `INSERT ... VALUES` or `INSERT ... SELECT` fail;
* what it cannot prove (changed CHECK/UNIQUE constraints, a CHECK on a new
  column, table rebuilds, new triggers or views, `REPLACE INTO`, DDL built at
  runtime, writes to `sqlite_master`) passes only with a reviewed entry in
  `scripts/station-schema-compat-reviewed.json`. Its key hashes the kind, the
  table, the statement, and the old table definition, so any later edit, or
  a proof from another release, needs a new review;
* new startup data migrations (`UPDATE`/`DELETE`/`INSERT ... SELECT` on an
  existing table) need a reviewed entry too; values old code misreads and
  HTTP contract changes between the coordinator and the gateway are not
  proved at all.

Because of that last point the list is signed only when the release is cut
with the workflow input `schema_compat_attested_from: vX.Y.Z`, the operator's
attestation that the data and API changes since that release keep its
binaries (and every later one) working beside this one; only proven releases
at or above it are listed. Without it the release signs an empty list and
every rollout takes the database rollback point. For the one-time cutover
from v1.8.336, cut the release with `schema_compat_attested_from: v1.8.336`.

On the one-time cutover, and on a blue/green colour rollout when
`PEARL_UPDATER_COMPATIBLE_SCHEMA_ZERO_DOWNTIME=1`, a candidate whose list
holds the installed release's fingerprint takes no snapshot and holds no
buyer. The setting is off by default: colour rollouts of a schema change
take the full path until the updater can rehearse the candidate's
migrations on a copy of the live databases before touching them. Set it
only for a release whose diff you reviewed for the attestation. Before installing it
records the live schema structure; after the coordinator restarts and after
the candidate color starts (before any buyer reaches it) it checks the
migrated databases: every table, index, view, and trigger still exists with
unchanged SQL; every column keeps its definition apart from its CHECK
(type, NOT NULL, default, COLLATE, REFERENCES, UNIQUE); the set of unique
keys on each existing table is unchanged; a new column is nullable or has a
default and its constraints name no other column and add no
REFERENCES/UNIQUE; no table constraint other than a CHECK is added or
removed; no new trigger touches an existing table. A changed CHECK on an existing column is left to the
release-time review (every rebuild is a reviewed item). A violation raises the
`malibu-station-updater-schema-compat` alert and rolls back by color swap;
the rollback **keeps the migrated databases** (the old binaries run on them),
so treat that alert as an incident: if the violation is real (the old
binaries cannot run on the kept schema), hold buyers and roll forward with a
fixed release; if it comes from live drift the source never had, the
rollback is safe. A rollback after a compatible migration
records the live schemas and the candidate that migrated them (nothing is
recorded if the schemas did not change): only a retry of that candidate, or
a release whose signed compatibility list includes the candidate's
fingerprint, skips the snapshot next time; any other release, and any
rollout after a violation, takes the full path. The record clears when one
of those releases commits, or when a release commits on the full path
with a database rollback point that may be restored.
A zero-downtime rollback restores the coordinator only after the candidate
color has exited, so its in-flight closes reach the coordinator that admitted
them.

Without `PEARL_UPDATER_COMPATIBLE_SCHEMA_ZERO_DOWNTIME=1` (the default)
colour rollouts of such releases take the full path; the cutover does not
read the setting.

## Database rollback points

A database snapshot is taken only when the candidate's schema fingerprint or
the live schemas differ from the committed release, or with `--snapshot`;
either selects the full path. It runs after every writer has stopped
(including any other gateway unit): a WAL checkpoint, then a plain file copy.
A busy checkpoint (a writer, or a reader holding a transaction past the
busy timeout), leftover WAL content, a hot rollback journal, or a file that
changes during the copy refuses the snapshot; it is never retried as a live
`sqlite3 .backup`.

## Operations that still restart a gateway

`scripts/station-cli-config.py` (stream ceiling, router backend) and
`deploy-station-vps.sh` restart `macprovider-gateway.service`, which is masked
in this layout: the former fail on the masked unit, and the latter refuses
when it finds the blue/green upstream file or the masked unit. Until they learn the color layout, apply a
`gateway.yaml`-only change by releasing it through the updater, or by starting
the idle color, publishing it, and stopping the old one by hand in the same
order the updater uses. `macprovider-archive-rotate` refuses to run in this
layout (it cannot quiesce a color; it exits 4), and so does
`archive-restore.sh`; keep the rotation timer disabled.
Until it learns to quiesce the active color, `gateway.db` is not rotated:
watch its size and rotate by hand in a planned full-path window if needed.

## One-time cutover (legacy → blue/green)

The updater performs the cutover as one journaled transaction, with no buyer
hold and no database snapshot:

1. Re-run `ops/station-updater/install-station-updater.sh` from the reviewed
   checkout. It also ships `gateway/dist/macprovider-gateway@.service` and
   `gateway/dist/nginx-gateway-bluegreen.conf` to
   `/usr/local/share/malibu-station/`; the cutover installs them from there.
2. Choose two free loopback ports and set, in the updater config:
   `PEARL_UPDATER_GATEWAY_LAYOUT=bluegreen`,
   `PEARL_UPDATER_GATEWAY_BLUE_LISTEN=127.0.0.1:<blue-port>`,
   `PEARL_UPDATER_GATEWAY_GREEN_LISTEN=127.0.0.1:<green-port>` (and
   `PEARL_UPDATER_GATEWAY_LEGACY_JOURNAL_DIR` if the legacy settlement journal
   is not `/var/lib/macprovider/settlement-journal`). From now until the
   cutover, every ordinary `--apply` refuses ("run the blue/green cutover
   first").
3. Plan (changes no service or database; like every updater run it first
   reconciles, which can finish an interrupted earlier retirement):

   ```sh
   sudo malibu-station-update --plan --cutover-bluegreen --tag <vX.Y.Z>
   ```

   The JSON adds `"cutover"` with the color, its listen address, whether the
   coordinator restarts, the schema decision (`unchanged` or `compatible`),
   both units' `MemoryMax`, and `"buyer_hold": false`. It refuses when: the
   layout is not `bluegreen`; a color record, upstream file, or loopback site
   already exists; a color is running; the legacy unit is not running, masked,
   or runs anything but `<install-root>/gateway --config
   /opt/macprovider/gateway.yaml` as `macprovider` with at most
   `/etc/macprovider/gateway.env` (and no `Environment=` beyond the
   template's); the legacy journal directory is not owned by `macprovider`,
   is not the journal `gateway.yaml` resolves, already carries `.retired`, or
   its parent does not let `macprovider` create `<journal>-blue`;
   `macprovider-archive-rotate.timer` is enabled; nginx sets
   `worker_shutdown_timeout`; the candidate
   gateway lacks `--instance`; the coordinator config would change; or the
   schema is neither unchanged nor proven compatible.
   Before applying, check read-only what the plan cannot see:
   * schema drift: apply the candidate's migrations to a copy of the live
     schema (`sqlite3 -readonly <db> .schema` into a scratch database) and
     confirm the updater's structural check reports nothing; an index,
     trigger or column the live databases carry but the source does not is
     rejected after the migration, with no rollback point;
   * migration cost: count the rows of every existing table the candidate
     rebuilds or indexes. Startup migrations run beside the serving gateway;
     the old gateway waits only its SQLite busy timeout for the write lock,
     and the coordinator answers no admits until its migrations finish.
     Time those statements on a copy and cut over only if they fit.
4. Apply, in a quiet period:

   ```sh
   sudo malibu-station-update --apply --cutover-bluegreen --tag <vX.Y.Z>
   ```

   Run it inside tmux (or screen), so a dropped SSH session cannot end it.
   A run that dies anyway is reconciled by the retry timer armed before the
   first change. If the cutover rolls back before the handoff, set
   `PEARL_UPDATER_GATEWAY_LAYOUT=legacy` until it is retried: daily
   `--apply` runs refuse while the layout says `bluegreen`.

A hangup or stop request before the handoff rolls back in process. From the
handoff until the legacy gateway is retired after the commit, Ctrl-C, hangups
and stop requests are ignored (a system shutdown still kills the run after its
stop timeout; the boot reconcile then completes forward). A `--reconcile` that
completes a cutover forward ignores them from its handoff to its commit.

What it does, in order (the legacy gateway serves through steps a–d and until it stops in step e):

a. Stops only the canary and auxiliary jobs; records the live schema
   structure; installs the changed binaries (the legacy process keeps its
   old binary inode).
b. Restarts the coordinator if its binary changed (bounded grace, no buyer
   hold; see "Coordinator restart"), checks the migrated schema, and waits for
   providers to reconnect and the ready-provider floor.
c. Installs the template unit, starts the blue color on its loopback port
   (its own binary copy and settlement journal), proves its health, version,
   and binary, and checks the migrated gateway schema. Blue's startup sweep
   only touches reservations it owns, so the legacy gateway's in-flight
   reservations are untouched.
d. Writes the upstream file and the loopback site and
   validates them with `nginx -t` and `nginx -T` (the site must be included;
   not loaded yet).
e. **Handoff (one-way):** disables and stops the legacy unit. v1.8.336 closes
   127.0.0.1:9443 at once and drains for a fixed 40 s, so any stream still running 40 s later is cut; with long-running
   streams expect most streams in flight at that moment to be cut once. As
   soon as the port is free, nginx reloads and owns it; new connections are
   refused only in that gap. Blue is enabled at boot here. The updater
   checks that a root-owned nginx executable (not the legacy process) holds
   the port, waits until it answers with the candidate
   version, and records blue as the active color. A failed handoff is
   retried once in-process.
f. Runs the serving gates (live binding, gateway serving, public identity,
   ready-provider floor), commits the release record, then, once the legacy
   process has exited, writes its journal's `.retired` marker as
   `macprovider` (blue then adopts its leftovers), moves the legacy unit file
   aside (`.retired`), and masks the unit.

### Cutover recovery

* **Fails before the handoff (a–d):** the updater rolls back automatically:
  stops blue gracefully and disables it at boot, removes the unloaded
  listener files, restores changed binaries, and restarts the coordinator on
  its previous binary only if it was restarted. The legacy gateway never
  stopped. A compatible schema migration stays (the restored binaries run on
  it). Blue's settlement journal (`<journal>-blue`) may hold closes it
  re-drove before the handoff, which the legacy gateway does not read:
  check it before retrying. Fix the cause and rerun.
* **Fails after the handoff (e–f):** the updater never returns to the legacy
  gateway automatically: a legacy start would run its startup sweep, which
  predates instance ownership and would expire blue's in-flight
  reservations. It raises the `malibu-station-updater-cutover` alert and
  keeps the phase journal. Before the handoff it arms a transient timer,
  `malibu-station-updater-cutover-forward.timer`, that runs `--reconcile`
  two minutes later and two minutes after every run until the journal is
  cleared (a run that finds the apply still holding the lock is a no-op;
  a failed run raises the updater alert), so a transient fault heals on its
  own. For a lasting fault, fix the cause (usually nginx), then run
  `sudo malibu-station-update --reconcile`: it starts what is missing (a
  color held back at boot is started even while it loops in auto-restart),
  completes the handoff idempotently, runs the gates, commits, and retires
  the legacy unit. A reboot in this state does the same through the boot
  reconcile. From the handoff on, the transaction gate refuses every start
  of the legacy unit (including manual `systemctl start`) while the active
  color record or the retirement marker exists.
* **Return to legacy** (emergency, only if blue itself cannot serve after
  the handoff): `sudo malibu-station-update --reconcile --abandon-cutover`,
  inside tmux or screen.
  Do not edit units or nginx by hand: the transaction gate refuses gateway
  starts while the journal exists. It restores the previous binaries,
  removes the loopback site and reloads nginx (127.0.0.1:9443 goes dark),
  stops blue and waits until it has exited (up to its 360 s drain, so its
  closes reach the coordinator that admitted them), removes the active color
  record, restarts the coordinator if the cutover restarted it, re-enables
  and starts the legacy gateway, runs the rollback gates, and clears the
  journal. Expect an outage from the nginx reload until the legacy gateway
  serves. An interrupted abandon resumes as an abandon on the next
  reconcile (boot, timer, or manual), never forward. It refuses before the
  handoff (the ordinary rollback applies) and after the commit. Only after
  it has finished set `PEARL_UPDATER_GATEWAY_LAYOUT=legacy` until the
  cutover is retried: with the layout changed while the cutover journal is
  past the handoff, both `--reconcile` and `--abandon-cutover` refuse.
  The legacy gateway does not read blue's settlement journal: closes blue
  had not settled are not replayed, and the legacy startup sweep expires
  their reservations. Check blue's journal directory before retrying.
* **Legacy retirement failed after the commit** (the
  `malibu-station-updater-gateway-color` alert, color `legacy`, or a reboot
  during the post-commit wait): every later updater run (`--reconcile`, the
  daily timer; the boot reconcile runs only while a journal exists) retries it once the legacy process has
  exited; the gate keeps refusing legacy starts meanwhile.

## Changing a color's port

Only for the idle color: update its `_LISTEN` key; the next rollout writes its
environment file when it starts. To move the active color, roll out once (so
the other color serves) and then change it.

## Failure handling

* `stable gateway listener serves …, but the active color record says …`:
  the upstream file and `gateway-color.json` disagree (a crash mid-swap that
  `--reconcile` did not finish). Run `--reconcile`; if no journal remains,
  point the upstream at the color that is running and healthy, reload nginx,
  and fix the record.
* `the <color> gateway color is still running`: the previous color is
  draining; wait up to the 400 s stop bound and retry.
* The `malibu-station-updater-gateway-color` alert: after a commit, the
  updater could not converge boot enablement or stop the previous color. The
  next run retries; inspect `systemctl status 'macprovider-gateway@*'`.
* A failed snapshot on the full path rolls back before anything was
  installed; find the remaining writer before retrying.
