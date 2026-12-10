# Pearl zero-downtime deploys: blue/green gateway

The Pearl updater (`ops/station-updater/malibu-station-update`) has two
rollout paths.

| Path | When | Buyer impact |
| --- | --- | --- |
| **zero-downtime** | `PEARL_UPDATER_GATEWAY_LAYOUT=bluegreen`, runtime-only release, schema unchanged, no `--snapshot` | none from the gateway; if the coordinator binary changed, a coordinator restart (see below) |
| **full** | legacy layout, catalog-bound release, schema change, or `--snapshot` | buyer hold + drain + stop-the-world, as before |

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
  and the previous color, which the transaction gate held back at boot.

### Coordinator restart

A changed coordinator waits up to `PEARL_UPDATER_COORDINATOR_STOP_GRACE_S`
(default 20 s) for `requests_active` to reach zero, then restarts. Under
steady traffic that rarely happens, so expect the full grace and then:

* new admits fail or retry for the few seconds the coordinator is down (the
  gateway's coordinator client retries refused connections for about 3 s);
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

Prerequisites, in order:

1. Merge and release a build with blue/green instance ownership (the gateway
   accepts `--instance`).
2. Re-run `ops/station-updater/install-station-updater.sh` (transaction-gate
   drop-in for `macprovider-gateway@.service`, reconcile ordering).
3. Install the current `gateway/dist/macprovider-gateway.service`
   (360 s shutdown drain, `TimeoutStopSec=400`) and deploy that release with
   the updater (full path), so the running legacy process has the long drain.
4. Confirm nginx sets no `worker_shutdown_timeout` and that
   `macprovider-archive-rotate.timer` is disabled.
5. Choose two free loopback ports and put them in the updater config as
   `PEARL_UPDATER_GATEWAY_BLUE_LISTEN` / `_GREEN_LISTEN` (leave the layout
   `legacy` for now).

Then, in a quiet period:

```sh
sudo ops/station-updater/gateway-bluegreen-cutover.sh --journal-dir <legacy settlement journal dir> --listen 127.0.0.1:<blue-port> --dry-run
sudo ops/station-updater/gateway-bluegreen-cutover.sh --journal-dir <legacy settlement journal dir> --listen 127.0.0.1:<blue-port>
```

The script holds the updater lock throughout. It starts the first color next
to the legacy unit, enables it at boot (and disables the legacy unit),
installs and validates the nginx loopback listener, stops the legacy unit
(which releases `127.0.0.1:9443` immediately and drains), reloads nginx (new
requests fail for the second or two between the release of the port and the
reload, once), waits until the legacy process has exited, writes the legacy
journal's `.retired` marker as the journal owner, moves the legacy unit file
aside and masks it, and records the active color. Finally set
`PEARL_UPDATER_GATEWAY_LAYOUT=bluegreen` and run `--plan`.

Never start a build without instance ownership, or the legacy unit, next to a
color: rollback in the blue/green layout is always a color swap.

### Cutover recovery

* Fails before step 2 (the color does not serve, nginx rejects the site):
  legacy still serves; the script undid the boot enablement and the site.
  Stop the color unit and rerun after fixing the cause.
* Fails in step 2 (port still bound, reload failed, listener does not answer):
  the color serves on its own port. Fix nginx, reload, and confirm
  `127.0.0.1:9443` answers; then finish step 3 by hand.
* Step 3 by hand, only after the legacy process has exited
  (`systemctl show -p MainPID macprovider-gateway.service` is `0`): write the
  `.retired` marker as the service user, move the legacy unit file aside,
  `systemctl daemon-reload`, `systemctl mask macprovider-gateway.service`, then
  step 4 (write `gateway-color.json` as the script does).
* To rerun from scratch, remove the upstream file and the loopback site the
  script created.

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
