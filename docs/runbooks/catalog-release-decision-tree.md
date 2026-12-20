# Catalog release decision tree (SPEC-023 §3.7.8-§3.7.10, #1688, #1693)

Pick the lane from what changed against the **live** release, not from what the
PR title says. Every lane below fails closed; none of them re-signs on Pearl.
Normative rules: `SPEC-023-R013` to `SPEC-023-R019` in
`specs/SPEC-023-installer-autotune-recommend.md`; the money invariants of a
price change are `SPEC-005-R013` (`specs/SPEC-005-billing.md` §5.6).

## Which lane

Walk the list top to bottom and stop at the first match. It follows
`catalog-release.py content-gate` lane order (most restrictive first).

1. **Release or feed `policy_version`, schema versions, feed `source`, any
   signer key id (including the Tier-2 key), `trusted-keys.json` bytes, the
   CLI payload, or artifact-bound on/off changed**: **full provider-app
   release**. Cut a signed CLI/Malibu.app release with a refreshed baked
   catalog (malibu-apple `docs/runbooks/provider-cli-release-verification.md`;
   the provider app and CLI are built there). The content
   lane refuses with `lane=full-provider-app`.
2. **`rate-card.json` changed** (after stripping restamp fields). Split by
   what changed:
   - `usd_per_million_credits`, or any row's `provider_share_bps` or
     `global_multiplier_ppm`: **runtime lane** (item 6). These are coordinator
     globals (`rewards.provider_share`, `rewards.global_multiplier`,
     `stats.rollup.usd_per_million_credits`). The content lane refuses with
     `lane=pricing-globals`.
   - The `default` row is removed: **invalid**, never ship it. The content lane
     refuses with `lane=invalid-release`.
   - Only the three credit fields of `rows` entries changed, rows were added,
     or non-`default` rows were removed: **catalog-content lane, pricing path**
     ([Pricing corrections](#pricing-corrections-operator-procedure)). This
     needs the enabling coordinator runtime release (the one that carries
     #1693) to be live on Pearl. Until it is, preflight is NO_GO on
     `pricing_host_state` ("#1693 enabling runtime release") and rows-only
     pricing still ships through the runtime lane (item 6). A served model
     that moves onto `default` or onto a different row without an entry in
     `acknowledged-pricing-moves.json` is refused with
     `lane=pricing-unacked-move`. Pricing may ride with the content changes of
     item 3 in one release.
3. **Candidate, demand, Tier-2 model entries, or the not-buyer-serving list
   changed, and nothing above**: **catalog-content lane**
   (`scripts/catalog-content-release.sh`, below). Eligible only when all of
   these hold:
   - policy, schema, keyring, signers and artifact-bound are unchanged vs live;
   - any rate-card change is rows-only (item 2) and goes through the pricing
     path;
   - the candidate feed is fresh (not older than 30 days, not more than 10
     minutes in the future);
   - the live content reconstructs a row of the release ledger (predecessor
     known, not `unknown-predecessor`);
   - the release is byte-equal to a reviewed full-40-hex commit that is an
     ancestor of `origin/main`, and that commit carries the release ledger and
     `not-buyer-serving.json`.
4. **Only dates and signatures changed** (candidate/demand/rate-card
   `version` + `generated_at`): **freshness-only renewal**. There is no
   weekly schedule: malibu-apple's `renew-release-discovery-head.yml` is dispatch-only (#1938,
   #1944), and current CLIs accept a head past its `expires_at`. An operator
   renews on demand when older CLIs must rediscover a target
   (`scripts/renew-autotune-static-feed.sh`, `docs/runbooks/autotune-feed-renewal.md`). The content lane refuses these with
   `lane=freshness-or-noop`. A renewal never carries a price change: rate-card
   drift vs live fails the renewal and names the pricing path or the runtime
   lane (`SPEC-023-R016`).
5. **Only the Tier-2 `issued_at`/`expires_at` (and its signature,
   `catalog_id`, `version`) changed**: **Tier-2 expiry renewal**. Merge the
   re-signed `tier2-catalog.json` to `main`. The next renewal copies
   it from `main` and its continuity check strips the Tier-2 signing envelope,
   so an expiry-only re-sign passes as freshness. Any Tier-2 model-entry change
   is content (item 3).
6. **Runtime-only coordinator deploy** (`coordinator/dist/deploy-station-vps.sh`).
   The deploy classifies its tag-pinned catalog against live with
   `catalog-release.py compare-live`:
   - `equivalent` (equal modulo restamp, and live Tier-2 does not expire before
     the tag's): no `current` swap, no window change. Live release is verified
     after restart.
   - `descends` (live reconstructs a row of the tag's ledger): activates the
     tag's release under the window and coverage rules below.
   - `regression` (live matches no ledger row): aborts before any mutation.
     `CATALOG_REGRESSION_OVERRIDE_REASON='<why>'` (1-200 printable ASCII, one
     line) activates anyway and logs the record. Prefer deploying a tag that
     carries the live catalog.
   - A pricing transaction journal (`/opt/macprovider/.pricing-txn`) makes the
     deploy abort right after it takes the lease, before step 0 (exit 12,
     `refusing: pricing transaction journal present`). Resolve it first
     ([Pricing txn](#pricing-txn)). Deploy tags older than #1693 lack this
     check: never run one while a journal exists.

A merged content PR **must be deployed through the content lane before the
next renewal**. The renewal copies catalog files from `main`, detects
the content drift against live, and fails (`content drift vs live feed`). The
feed then ages toward the 30-day expiry until someone ships the content.

## Content lane: operator procedure

`scripts/catalog-content-release.sh` runs on the operator's machine. It needs
no signing key and never re-signs. The release is built from
`git archive <commit>`, never from the working tree.

### Prerequisites

- **Host readiness, before any pricing release.** `pricing_host_state` is GO
  only after a full malibu-core `coordinator/dist/deploy-station-vps.sh` deploy
  (it installs `coordinator-pricing-recover`, the recovery and closer units,
  the guard drop-in, `/opt/macprovider/coordinator-config-guard.sh` and
  `coordinator-deploy-recover`) **and** the updater bundle installed from the
  running tag (`malibu-station-update`, `macprovider-tier2-enforcement-watchdog`,
  `coordinator_config_guard.py`). Every one of those files is hashed against
  the release commit on `origin/main`; a copy installed from a tree whose bytes
  differ stays NO_GO. Run
  `scripts/catalog-content-release.sh --host-check --commit <origin/main sha>`
  first (read only); follow [Enabling rollout (once)](#enabling-rollout-once)
  until it exits 0.
- A clean checkout whose `scripts/` tooling is byte-equal to the commit
  (`tooling_matches_commit`). The commit must be on `origin/main`.
- Pearl SSH: `PEARL_SSH` (an ssh destination or ssh_config alias, default
  `pearl`), optionally `PEARL_SSH_IDENTITY` with `PEARL_SSH_KNOWN_HOSTS` (a
  pinned known_hosts file; required whenever an identity is given).
- Canary: `CATALOG_CANARY_PROVIDER_ID`, `CATALOG_CANARY_SSH_TARGET`,
  `CATALOG_CANARY_SSH_KEY`, `CATALOG_CANARY_INSTALL_DIR`, and a bearer through
  one of `CATALOG_CANARY_AUTH_TOKEN`, `CATALOG_CANARY_AUTH_TOKEN_FILE`, or
  `CATALOG_CANARY_AUTH_TOKEN_KEYCHAIN_*`. The deploy script documents the same
  variables. The bearer must be the coordinator operator key. The script proves
  that by digest only and passes the bearer only through `curl --config` on
  stdin.
- Optional: `REMOTE_AUTOTUNE_DIR` (default `/opt/macprovider/autotune`),
  `COORDINATOR_UNIT` (default `macprovider-coordinator`),
  `CATALOG_EVIDENCE_WATCH_SECONDS` (600), `CATALOG_EVIDENCE_POLL_SECONDS` (30),
  `CATALOG_CANARY_RECOVERY_SECONDS` (1800; a large model such as
  GLM-5.3-Flash keeps the canary's status silent for 7-13 minutes while it
  loads, and the wait ends as soon as the canary proof passes),
  `CATALOG_EVIDENCE_SETTLE_SECONDS` (30), `AA_LEASE_MAX_SECONDS` (the larger
  of 2700 and the sum of the lane's waits: 900 + coordinator ready + canary
  recovery + watch + gateway convergence + 6 x settle seconds),
  `AA_LEASE_ROLLBACK_SECONDS` (300 + 2 x coordinator ready seconds). The
  controller sends a heartbeat on the lease channel every
  `AA_LEASE_HEARTBEAT_SECONDS` (10). The Pearl lease runner exits and frees
  both locks when no frame arrives for `AA_LEASE_IDLE_SECONDS` (180), so a
  dead controller never leaves an orphaned runner holding them.
- No coordinator deploy, renewal, Pearl update, or Tier-2 enforcement
  transaction is in progress (`pearl_locks_free`), and no pricing transaction
  journal exists (`pricing_txn_absent`).

### Run

```bash
scripts/catalog-content-release.sh --preflight --commit <40-hex sha>
# read the verdict; fix every failing check; then:
scripts/catalog-content-release.sh --deploy --commit <same sha>
```

`--preflight` prints one JSON line on stdout and changes nothing:

```json
{"go": false, "checks": [{"name": "window_coverage", "ok": false, "detail": "..."}]}
```

`go` is true only when every check passes. Read the `detail` of each
`ok: false` check. The checks are `commit`, `tooling_matches_commit`,
`release_assembled`, `canary_config`, `pearl_reachable`, `pearl_locks_free`,
`pricing_txn_absent`, `config_applied`, `rollback_preconditions`,
`content_gate`,
`buyer_serving_e2e`, `coordinator_dry_load`, `window_coverage` (or
`window_override`), `canary_token_operator_key`, and `canary_reachable`. A
release that changes rate-card rows adds `pricing_release`,
`pricing_host_state`, `pricing_effective_diff`, and `pricing_gate`, and its
verdict carries a `pricing` object (`null` otherwise). A pricing-only release
also adds `pricing_only`, its three canary checks pass as "not required", and
`pricing_only` is `true` in the verdict ([Pricing corrections](#pricing-corrections-operator-procedure)).
`--deploy` runs the same preflight in the same invocation. It proceeds only on
GO, and it re-runs coverage and config identity under the Pearl lease before
mutating anything.

`rollback_preconditions` verifies the live release with
`verify-directory --rollback-target`; the full deploy's live check and the
pricing-recovery helper use `--allow-expired-tier2`, which implies it. A live
release published before a newer verifier rule may fail that rule. When the
coordinator already tolerates it (for example, it denies only the affected
artifacts at admission), pin the release's artifact-feed sha256 under its
ledger release id in `ROLLBACK_SEPARATION_GRANDFATHER_RELEASES` in
`scripts/catalog-release.py` through a reviewed PR. Never relax the rule for
incoming releases. The pins carry an expiry date that a test enforces: remove
them once their releases have left the retained window (SPEC-023 v0.22.65).

### Exit codes

| Code | Meaning | Action |
| --- | --- | --- |
| 0 | preflight GO, or deploy activated and every evidence step passed; `--recover-pricing-txn`: journal resolved or none | none |
| 1 | usage, environment or operational error, with no activation (or before it) | fix and rerun |
| 3 | preflight NO_GO, or a pricing release without the matching `--pricing-diff-sha256`; nothing was mutated | fix the failing checks, or review the price table and acknowledge |
| 4 | activated, evidence failed, rolled back to the prior release | read the failing evidence step; do not rerun unchanged |
| 5 | rollback incomplete; `--recover-pricing-txn`: stopped with the journal kept | [Rollback failed](#rollback-failed); pricing: [Pricing txn](#pricing-txn) |
| 6 | Pearl lease lost after activation may have started; state unknown, NOT rolled back | [Lease lost](#lease-lost); pricing: [Pricing txn](#pricing-txn) |
| 71 | interrupted, or lease lost before activation (rolled back first through the lease if already activated) | confirm state per the log, then rerun |

### Evidence after activation

- **(a)** The coordinator serves feeds and sigs byte-equal to the release, and
  `/v1/autotune-release` reports its release id.
- **(b)** journald shows an `autotune_feed_sighup_reload` event for this
  version with the release's Tier-2 id and sha, and no `... reload rejected`
  line. The applied-config record has `source=sighup` with the pre-HUP
  digests.
- **(c)** The canary restarts onto the release, and the coordinator admits it
  on the new release id and candidate sha with catalog source `coordinator`.
  Skipped for a pricing-only release.
- **(d)** For the watch window, no `catalog_incompatible` rejection appears
  after the SIGHUP for a `(release id, candidate sha)` key that the
  pre-activation validation admitted, and catalog-unavailable does not
  increase. Rejections of keys that were already inadmissible before
  activation are logged as chronic diagnostics only (SPEC-023-R017(d)): the
  release did not cause them, and failing on them would block every release
  while any stale provider is connected.
- **(e)** A model that is newly buyer-serving, or re-hashed vs live, needs a
  strict-pin buyer request and a settlement row. No noninteractive production
  harness exists for that, so **(e) is a preflight NO_GO**
  (`buyer_serving_e2e`) while any connected provider already serves that model
  (matched in `/poolz` by served hash, model id, or candidate key).
  When no connected provider serves it, for example a model only a provider
  release that is not live yet can serve, no buyer request can reach it at
  activation: **(e) is owed** (SPEC-023-R017 5(e), v0.22.26). The verdict lists
  the models in `buyer_serving_e2e_owed`, the deploy re-checks `/poolz` under
  the lease (a provider that started serving one stops the deploy before any
  mutation) and logs `(e) OWED: ...`, and `scripts/ops/catalog-activate.sh`
  keeps a post-activation `buyer_serving_e2e` step open, across later releases,
  until it is recorded: the provider release that first serves the model
  restarts its canary onto the live release, sends one buyer request for the
  model through the gateway (attributed to the canary by its `request_log`
  session), and checks its settlement row; the operator records it with
  `next --done buyer_serving_e2e`, naming the model. A deploy with
  nothing newly buyer-serving logs "(e) not required". The runtime lane
  (`deploy-station-vps.sh` with `CONFIG_MODE=preserve-live`) cannot carry a
  release that also adds rate-card rows: the live `rewards.rate_card` lacks
  them and the coordinator's rate-card parity check rejects the release.

When (a) and (b) passed, the failure was (c), and `/poolz` shows live adopters
of the failed release, the rollback keeps that release in the window instead of
stranding its adopters. It never evicts a retained release that has adopters.

## Pricing corrections: operator procedure

A rows-only rate-card correction (item 2) goes live through the content lane
without a runtime release (`SPEC-023-R019`). Billing reads the base-yaml
`rewards.rate_card` rows and refuses any load whose rows differ from the
signed `rate-card.json` (`SPEC-005-R011`), so the lane changes both in one
journaled host transaction: Pearl's live `coordinator.yaml` gets the reviewed
commit's `rate_card` block, `current` and the window move to the release, and
one SIGHUP applies them together.

Needs the enabling coordinator runtime release (the one that carries #1693)
live on Pearl, with its recovery helper, units, and guard-bearing writers
installed. Without it, `pricing_host_state` is NO_GO.

**Pricing-only releases need no canary.** A pricing release is pricing-only
when `catalog-release.py pricing-only-check` passes against the live release:
the only content drift is `rate-card.json` (same `feed_continuity_drift` rule
as the freshness renewal), the row key set is unchanged, every other
rate-card field is unchanged, and only the three credit rates of existing rows
moved. Providers never bill; the coordinator applies the card. So preflight
records `pricing_only` and marks `canary_config`,
`canary_token_operator_key` and `canary_reachable` "not required", deploy
skips evidence (c), and the canary is never contacted. The verdict carries
`"pricing_only": true`. The lane derives this itself, again under the lease.
`CATALOG_CANARY_AUTH_TOKEN` (the coordinator operator key) is still needed:
window coverage and evidence (d) read `/poolz` with it. Any other drift (row
added or removed, `provider_share_bps`, `global_multiplier_ppm`, another feed)
keeps every canary gate.

### Enabling rollout (once)

A full coordinator deploy alone does not enable pricing: it installs the
recovery helper, the closer unit and the shell guard, but not the Pearl
updater, the Tier-2 enforcement watchdog or the Python guard module, and the
pricing preflight hashes all of them against the release commit on
`origin/main` (`scripts/pricing-lane-installed-writers.txt`).

**Which tag.** Use a signed release tag `<tag>` on `main` cut **after** the
change that ported this lane (pinned `bound-release-package-resolved/` copies)
merged. The full deploy runs the tag's own `catalog-release.py verify`, and
the catalog binds a provider release that is not in this repository's
history; an older tag (v1.8.336-v1.8.338) has no pinned copy and aborts the
deploy at that verify. The tag must also carry `origin/main`'s bytes of every
file `--host-check` hashes: the five `PRICING_INSTALLED_FILES` entries in
`scripts/catalog-content-release.sh` (`coordinator/dist/coordinator-pricing-recover`,
`coordinator/dist/systemd/macprovider-coordinator-deploy-recovery.service`,
`coordinator/dist/systemd/macprovider-coordinator-deploy-guard.conf`,
`coordinator/dist/systemd/macprovider-coordinator-pricing-close.service`,
`scripts/lib/coordinator-config-guard.sh`) and every repo path in
`scripts/pricing-lane-installed-writers.txt`:

```bash
git diff --quiet <tag> origin/main -- \
  coordinator/dist/coordinator-pricing-recover coordinator/dist/systemd \
  scripts/lib/coordinator-config-guard.sh scripts/pricing-lane-installed-writers.txt \
  $(awk '!/^#/ && NF {print $2}' scripts/pricing-lane-installed-writers.txt)
```

If any differs, steps 1-3 install the tag's bytes, `--host-check` and every
pricing preflight hash them against `origin/main`, and `pricing_host_state`
stays NO_GO naming the file (`... is sha ..., not the commit's guard-bearing
bytes`); the updater bundle (step 3) also refuses such a tag for its three
writers. Cut a new tag instead.

Do the steps in this order. Each step needs the one before it: the full deploy
refuses unless the tag's coordinator is already installed, and the updater
bundle installs only from the tag `/healthz` reports.

The pre-migration updater (`macprovider-pearl-updater`, left installed by
`ops/station-updater/migrate-pearl-to-station.sh` for rollback) must stay
disabled: `pricing_host_state` refuses while
`macprovider-pearl-updater.timer` or `.service` is enabled or active, while
`macprovider-pearl-updater-reconcile.service` is active, while
`/run/lock/macprovider-pearl-updater.lock` is held, or while
`/var/lib/macprovider-pearl-updater/` holds an open transaction.

1. **Runtime pair: make `<tag>` the running tag.** On Pearl, install the signed
   coordinator/gateway pair of `<tag>` with the installed updater
   ([Pearl release updater](../../ops/runbooks/pearl-release-updater.md)):
   `sudo /usr/local/sbin/malibu-station-update --plan --tag <tag>`, then
   `sudo /usr/local/sbin/malibu-station-update --apply --tag <tag>`.
   `deploy-station-vps.sh` never replaces the coordinator binary by itself
   (`refusing coordinator-only replacement`).
2. **Full coordinator deploy from `<tag>`.** From the operator machine, on a
   clean checkout of `<tag>` (the script refuses anything but a signed
   release-tag checkout), run `coordinator/dist/deploy-station-vps.sh` with
   `CONFIG_MODE=preserve-live` (never a binary swap). This installs the
   applied-config record fields, `coordinator-pricing-recover`, the recovery
   unit with both `ExecStart=` lines, the closer unit, the guard drop-in with
   `Wants=`, `/opt/macprovider/coordinator-config-guard.sh` and
   `coordinator-deploy-recover`.
   - **Connected providers.** Pearl normally has connected providers, so the
     deploy refuses early (`Refusing EARLY (pre-scp)`, exit 4). Run the enabling
     deploy in the low-traffic window with `FORCE_RESTART=1`: the restart drops
     every provider session once (providers reconnect on their own) and the
     override is written to `/var/lib/macprovider/last-deploy-bypass.json`.
     Record the bypass in the rollout issue. Do not drain providers by hand.
3. **Updater bundle from the running tag.** From a clean worktree at
   `origin/main`, run
   `PEARL_RUNTIME_TASK=updater-bundle scripts/ops/station-runtime.sh status`,
   then `next --run`. It reads the running tag from `/healthz`, requires it to
   be origin's signed annotated tag on `origin/main` with the same
   `malibu-station-update`, `macprovider-tier2-enforcement-watchdog` and
   `coordinator_config_guard.py` bytes as `origin/main`, stages `git archive`
   of that tag on Pearl, takes the updater and coordinator-deploy locks, and
   runs `ops/station-updater/install-station-updater.sh` from the staged tree
   as root. No restart: the installer only runs `systemctl daemon-reload`.
4. **Verify the host.** `/healthz` reports the tag;
   `systemctl show -p Requires,Wants macprovider-coordinator` lists the recovery
   and closer units; `systemctl show -p LoadState --value malibu-station-updater-alert@macprovider-coordinator-pricing-close.service.service`
   is `loaded` (the closer's `OnFailure=` instance); `/run/macprovider/coordinator-applied-config.json` carries
   `rate_table_sha256`, `signed_rate_card_sha256`, `autotune_release_id` and
   `billing_snapshot_id`.
5. **Host check.** From the operator machine, on a clean checkout of
   `origin/main`:
   ```bash
   scripts/catalog-content-release.sh --host-check --commit "$(git rev-parse origin/main)"
   ```
   It is read-only and needs no release: it runs `pricing_host_state` (plus
   commit, tooling, lock, journal and applied-config checks) against that
   commit and prints one JSON verdict. The commit is the one the pricing
   release will be cut from (`origin/main`), not the tag's: the installed
   files are hashed against it. Exit 0 = Pearl is ready for a pricing
   correction; any failing check names the step above that was skipped (the
   detail leads with the operator hint). `scripts/ops/catalog-activate.sh`
   points here when a pricing preflight fails only on `pricing_host_state`.
   A `--preflight` of the live release itself cannot pass
   (`rollback_preconditions: ... already exists on Pearl`), and a non-pricing
   preflight never runs `pricing_host_state`.

If `origin/main` later changes any file in the installed-writers list, repeat
steps 1-5 with a tag that carries the change before the next pricing
correction.

**Runtime floor.** The first pricing correction's journal `begin` writes
`/opt/macprovider/.pricing-runtime-floor`. From then on the enabling runtime
is the minimum: never deploy, restore, or update to a coordinator older than
it ([Pricing runtime floor](#pricing-runtime-floor)). Treat step 1's tag as
that floor from the moment you run the first correction.

**Window slots.** Every pricing correction mints a new release id and takes
one of the three `.previous-target` slots, exactly like a renewal
([Window semantics](#window-semantics)). Providers that never restart keep
advertising older releases; a fourth activation in a row can make
`window_coverage` NO_GO. Restart (or wait out) such providers, or use a logged
`CATALOG_WINDOW_OVERRIDE_REASON`.

### Author the PR

One PR to `main` (it merges only with `ci-required` green), carrying all of:

- The price change in `catalog/autotune/rate-card-source.json`, the authoring
  source ([Rate-card source](#rate-card-source)). Never edit `rate-card.json`
  by hand: `generate` rebuilds both copies (`catalog/autotune/rate-card.json`
  and `catalog/static/rate-card.json`) from the source. Change only the three
  credit fields of a row, add rows, or remove non-`default` rows. Leave
  `usd_per_million_credits`, `provider_share_bps`, `global_multiplier_ppm`,
  `policy_version`, and schema versions alone.
- The matching `rewards.rate_card` block of
  `coordinator/dist/coordinator.yaml`
  (`python3 scripts/catalog-release.py emit-coordinator-rate-card` projects it
  from the source; paste the changed rows over the old ones). The lane
  installs this block verbatim, so price provenance comments go inside it.
  Edit nothing else in the file: the lane proves the rest of Pearl's live yaml
  is unchanged, and a `rewards.provider_share` / `rewards.global_multiplier`
  change is runtime lane.
- The re-cut, signed release under a **new** release id (signatures,
  `release.json`, ledger row), cut offline as in
  [Cutting and signing a release](#cutting-and-signing-a-release), including
  its `pricing-only-check` and `compare-live` against the live release.
- `catalog/autotune/acknowledged-pricing-moves.json`: one entry
  `{"model": "<served name>", "from_row": "<old row key>", "to_row": "<new row key>"}`
  for every served model that resolves to a different row after the change
  (a removed row drops it to `default`; an added row can capture names that
  resolved to `default` or to another row before). Two cases need no entry: a
  pure price change inside the same row, and an added row's own key moving
  from `default` onto that row (the name exactly equal to the new row key;
  the effect of adding the row). Every other capture by an added row (a
  normalized spelling such as `mlx-community/<Model>-4bit` or `Org/Model`, or a
  name that resolved to another row) needs its entry. The file is read from
  the reviewed commit, so a move you missed shows up as a
  `pricing_effective_diff` / `content_gate` NO_GO (`pricing-unacked-move`)
  after merge and needs a follow-up PR.

Before deploying, check the overlay: `/etc/macprovider/coordinator.pearl-overlays.yaml`
must carry no `rate_card`, `routed_rate_card`, `provider_share`,
`global_multiplier`, or `usd_per_million_credits` key (preflight refuses
otherwise).

### Preflight and the price table

```bash
scripts/catalog-content-release.sh --preflight --commit <40-hex sha> > verdict.json
```

On Pearl, preflight splices the commit's block into a copy of the live yaml
(live yaml bytes never leave the host), dry-loads it with the live binary, and
computes the effective-price diff. The pricing checks:

| Check | NO_GO means |
| --- | --- |
| `pricing_txn_absent` | a journal exists: [Pricing txn](#pricing-txn) first |
| `pricing_release` | the commit lacks `coordinator.yaml` or `acknowledged-pricing-moves.json`, or its `rate_card` block does not match the release rows |
| `pricing_host_state` | foreign recovery state (deploy snapshot, updater or Tier-2 transaction, live journal temp dir); pricing keys in the overlay; the installed helper, units, or guard-bearing writers differ from the commit; served card, on-disk `current` card, and applied-config record disagree (prior not settled); the coordinator lacks the #1693 applied-config fields (`pricing needs the #1693 enabling runtime release`: [Enabling rollout](#enabling-rollout-once)); or the recovery unit lacks the pricing pre-start (`pricing recovery DISABLED`: a pre-#1693 deploy script ran; re-run the enabling rollout from a tag whose ledger carries the live release, [Pricing runtime floor](#pricing-runtime-floor)). Operator hints lead the detail |
| `pricing_effective_diff` (request log) | `cannot locate the request_log: storage.db_path ...`: the request_log is read from the coordinator's effective `storage.db_path` (overlay over base, else `coordinator.db`, relative to `/opt/macprovider`); the named database does not exist |
| `pricing_effective_diff` | a served name moves rows without an acknowledgement, or the splice/dry-load disagrees with the applied config |
| `pricing_gate` | the content gate, rerun against the fetched diff, refused (`pricing-globals`, `pricing-unacked-move`, or a digest mismatch) |

The price table goes to stderr, one line per affected served name:

```text
[catalog-content] pricing: effective price changes (credits per Mtok: prompt / cache-hit / completion)
[catalog-content]   <model>: <old p> / <old c-h> / <old c> -> <new p> / <new c-h> / <new c> (row <old> -> <new>)
[catalog-content]   <name> (resolved by the live binary): <old p> / <old c-h> / <old c> -> <new p> / <new c-h> / <new c> (row <old> -> <new>)
[catalog-content] pricing: acknowledge with --pricing-diff-sha256 <64 hex>
```

The name set covers catalog keys and served model ids of the candidate,
current, and window releases, every row key of both tables, and the distinct
`request_log.model` values of the last 30 days. Those last names are
buyer-controlled: control characters are shown escaped (`\xNN`). Read every
line. Names outside the Python key grammar are resolved by the live
coordinator binary and shown as `(resolved by the live binary)`. The digest on
the last line is the ack: it covers the effective diff and every such
resolution (row key and all three rates, old and new), so it names exactly
this table.
The same value is `pricing.pricing_diff_sha256` in `verdict.json`.

### Deploy

```bash
scripts/catalog-content-release.sh --deploy --commit <same sha> \
  --pricing-diff-sha256 <digest from the table> --preflight-verdict verdict.json
```

- Without `--pricing-diff-sha256`, or with a different digest, deploy exits 3
  and prints the digest to acknowledge. Review the table again; do not copy the
  digest blindly.
- `--preflight-verdict` reuses the name set the reviewed preflight pinned, so
  a name that aged out of the 30-day window since does not invalidate the ack.
  Under the lease the diff is recomputed over those names plus newly seen
  ones; only a new name with an unacknowledged move refuses.
- Under the lease every pricing check reruns. Any moved digest (live yaml,
  overlay, applied record, diff) stops the deploy with nothing mutated: rerun
  preflight.
- A pricing-only release must still be pricing-only under the lease, or the
  deploy stops with nothing mutated.
- Then the lane writes the journal (`/opt/macprovider/.pricing-txn`), installs
  the candidate yaml, swaps `current` and the window, sends one SIGHUP, and
  collects evidence. Any failure rolls yaml, `current`, and the window back
  together and re-HUPs (exit 4).
- Every SIGHUP (publish, rollback, recovery) goes only to a READY coordinator:
  unit active and answering `http://127.0.0.1:8444/healthz` with a stable
  MainPID. A booting coordinator is waited for up to
  `CATALOG_COORDINATOR_READY_SECONDS` (default 900); a stopped one is never
  signalled. When the rollback's re-HUP cannot be proven, the lane restarts the
  coordinator (controlled) and waits for it to be ready (same bound) before it
  judges the boot record, so a slow boot is not a failed rollback.

**After rolling back a pricing PR** (exit 4, or a recovered journal), `main`
still carries the reviewed-but-not-live rate card. Revert the pricing PR on
`main` (or re-ship it) before the next renewal or content release:
otherwise renewal fails `content drift vs live feed in rate-card.json` and any
content release cut from `main` silently becomes a pricing release.

### Evidence and alerts

On top of content-lane evidence (a)-(d):

- **(a)** also covers `/v1/rate-card` and `/v1/rate-card.sig`.
- **(b)** also needs an applied-config record with `source=sighup`, loaded at
  or after the SIGHUP, whose config digest is the candidate, overlay
  unchanged, `rate_table_sha256` and `signed_rate_card_sha256` equal the
  preflight's expected values, and `billing_snapshot_id` greater than the
  prior. `autotune runtime economics reload rejected` counts as a rejection.
- **(s)** before `verified`, still under the lease, on-disk yaml, overlay,
  `current`, window, and release set equal the journal's candidate.

A success ends with
`pricing: rate table <sha> and signed card <sha> live (diff <sha>)`. Record
the commit, the diff digest, the rate-table digest, and the new
`billing_snapshot_id` in the PR or issue.

After the lease is released the lane polls the public card
(`CATALOG_GATEWAY_RATE_CARD_URL`, default `https://api.malibu.tech/v1/rate-card`)
for up to `CATALOG_GATEWAY_CONVERGENCE_SECONDS` (660). `ALERT (informational,
not rolled back)` means the gateway cache has not caught up. Billing switched
at the SIGHUP (`SPEC-005-R013` I2/I3); the public card is a recommendation
feed. Check the gateway, never roll back a correct price for it.

Marking the journal `verified` and finalizing it are separate steps:

- `ALERT: the pricing journal could not be marked verified` exits 5. The run
  did not succeed. The journal stays in `verifying` and every config writer
  refuses. `--recover-pricing-txn` rolls the unverified transaction back
  ([Pricing txn](#pricing-txn)).
- `ALERT: the pricing journal is verified but could not be finalized` exits 0.
  The price is live, and a `verified` journal is never rolled back: the helper
  refuses any phase change out of `verified` (or `rolled-back`), and an
  interrupted run or rollback only validates and finalizes the candidate. Run
  `--recover-pricing-txn` to finalize it.

### Wholesale statements

The same coordinator release changed how D1a wholesale statements price
(`SPEC-005` §11.7):

- Each `request_log` row is priced at its own rate generation (its linked
  `config_snapshot_id`, else the snapshot in effect at `ts_utc`), not at the
  current table. A price change never re-prices earlier requests.
- The statement has one line per model. For its gross, the model's source
  rows are grouped by `(resolved rate row, global_multiplier_ppm)` of their
  generation, each group is priced on its own, and the line's gross is the
  sum of those group grosses. A model repriced mid-month is still one line.
- A model-month above 10,000,000 tokens is no longer zeroed (the per-request
  cap does not apply to the aggregate). A regenerated draft for such a month
  now shows the real amount; issued statements change only with `force=true`. A total above int64 fails the statement.
- A row with no billing snapshot linked and none in effect at its timestamp
  fails the statement closed (`wholesale row has no billing config
  generation`); it does not bill at the current table.
- A row is linked through its provider identity at the persisted attempt
  ordinal and, for an ambiguous attempt, at the hot path's re-derived ordinal.
  An identity with no snapshot id counts as absent. If both link a snapshot
  and they price the row differently (rate row or multiplier), the statement
  fails closed (`wholesale row links conflicting billing config
  generations`).

### Moving a routed model to `billing.routed_rate_card`

A routed (upstream-served, non-native) model priced in the signed card can move
to the coordinator's SIGHUP-reloadable `billing.routed_rate_card`
(SPEC-005 §5.6.1) without any price change. It takes two steps, in this order.
The coordinator refuses a routed key that differs from a signed or
`rewards.rate_card` row, and a signed row removed before its routed row is live
drops that model to `default`. So neither step may be skipped or reordered.

Prerequisites, both live:

- a gateway whose price lookups (`/v1/rate-card?model=`, `?expand_aliases`,
  `?include_routed=1`, swarm USD budgets, fallback price ranking, discovery
  price parity) read the coordinator's merged signed and routed view. An older
  gateway reads signed rows only, so moved models vanish from those paths.
- a coordinator that accepts an identical routed and `rewards.rate_card` overlap,
  and whose pricing release tooling judges moves on the merged table.
- **no rollback target without that tolerance.** A coordinator binary that predates
  it refuses the step-1 overlap in config validation and does not boot. Do
  step 1 only after the deploy that ships the tolerance is finalized, with no
  deploy-recovery snapshot, updater rollback binary or watchdog restore target
  older than it. Keep the time between step 1 and step 2 short.
- **routed rows already live are in the narrow layout.** Every pricing release
  now reads the live base `billing.routed_rate_card`. Rows in the overlay, in
  another layout, or with the cache-hit rate omitted make every pricing release
  NO_GO, not only moves. Before the first pricing release on this tooling, move
  any existing routed rows into the base yaml in the layout below, with all
  three rates spelled out. SIGHUP, and confirm that `rate_table_sha256` is
  unchanged.

The preflight also checks that the effective table it priced (release rows
plus the routed rows the script read) is byte-for-byte the table the live
binary loaded (`rate_table_sha256`). Any difference in how the routed card is
read refuses the release.

**Step 1 (no catalog release).** Add each moving model to
`billing.routed_rate_card`, with exactly the key and the three credit rates of
its `rewards.rate_card` row. Spell `prompt_cache_hit_credits_per_mtok` explicitly
on both sides. Make this edit in the live base `coordinator.yaml` and in
`coordinator/dist/coordinator.yaml` in the same reviewed PR. The routed card is
base-owned like `rate_card`: preflight refuses an overlay that carries
`routed_rate_card`. Use the narrow layout the release tooling reads: column-0
`billing:`, `routed_rate_card:` at 2 spaces, rows at 4, fields at 6. Then
SIGHUP. Check that the applied `rate_table_sha256` is unchanged (rewards rows
still win every lookup), and that `/v1/rate-card?model=<key>` still resolves.

Before step 2, probe every serving gateway colour for the merged view. While
the signed row exists, `?model=<key>` answers 200 on any gateway, so it proves
nothing. Probe instead:
- `/v1/rate-card?include_routed=1` must answer without
  `Cache-Control: public, max-age=300`. A gateway without the merged view
  ignores the query and serves the signed card with that header.
- if any key is already routed-only, `/v1/rate-card?model=<that key>` must
  answer 200 with `X-Malibu-Rate-Card-Merged: routed`. An older gateway
  answers 404.

After step 2 an older gateway answers 404 for the moved key, and its swarm
budgets and price ranking lose the model. After step 2 that needs a forward
pricing release to undo.

**Step 2 (pricing release).** Remove the same rows from
`catalog/autotune/rate-card-source.json` and from the `rewards.rate_card` block
of `coordinator/dist/coordinator.yaml`. The reviewed commit must still carry
the step-1 `billing.routed_rate_card` rows: the content gate merges the
commit's routed rows, and preflight merges the live ones. A move is accepted
only when both say it is none.

- Expect the price table to list no line for any moved model.
- Expect the gate's `pricing.removed` (and `rows.removed` in the diff) to list
  the dropped signed rows.
- No acknowledgement entry is needed.
- A moved model that shows `-> default` means its routed row is not live, or
  differs. Stop and fix step 1.
- Removing a row is not pricing-only, so the canary gates apply.

Before step 2, never move:

- a model in `autotune-candidates.json` (native), or an alias of one;
- a model in a fixed gateway listing that requires a signed row;
- `default`.

Plans and the Unlimited default resolve from the merged signed+routed rate card
(`billing.EffectiveRewardsConfig`, `buyer.Server.CurrentRewardsConfig`,
`billing.RateForArtifactWithRouted`, and `ledger_config_snapshots` populated
from the merged table). They may leave `rewards.rate_card` in step 2 once step 1
is live; rollback before step 2 leaves their signed rows intact, and rollback
after step 2 uses the forward-pricing-release path below.

Rollback:
- Before step 2: delete the routed rows and SIGHUP.
- A step-2 transaction that fails before verification recovers in-lane
  (exit 4 or a recovered journal): the step-1 yaml and the prior release come
  back together, and the identical routed rows are tolerated.
- After step 2 has verified: there is no release rollback. Re-add the identical
  rows with a forward pricing release (the overlap is tolerated), then delete
  the routed rows if wanted.

After step 2, a moved model is priced only by unsigned routed config. Later
edits to its row go through SIGHUP, not the pricing lane and its acknowledged
price table.

## Cutting and signing a release

Every lane ships bytes that were signed **offline**, on the operator machine
that holds the static-feed key, and merged to `main`; nothing re-signs on
Pearl. Work from a clean branch off `origin/main`.

### Rate-card source

`catalog/autotune/rate-card-source.json` is the SPEC-023 §3.3.1 rule 3
authoring source of the rate card. Closed top level `{schema_version,
generated_at, policy_version, usd_per_million_credits, provider_share_bps,
global_multiplier_ppm, rows, classes}`. It is never served, never baked, never
bound in `release.json` and never in the ledger feed set. `generate` expands it
into the published `rate-card.json` `rows`:

- An explicit source `rows` entry always wins over its key's class.
- Class expansion fills only keys with no explicit row; `rate_class` lives on
  the artifact feed's model entry (`autotune-artifacts-source.json`), never on
  a candidate row. A `recommendable` key whose class has no rates in `classes`
  fails the release closed.
- `classes` carry only the three credit-rate fields. `provider_share_bps` and
  `global_multiplier_ppm` are release-global and are written onto every
  published row from the source's top level.

The release gate (§3.3.1 rule 9, run by `generate` and `verify`) refuses to
cut until `coordinator/dist/coordinator.yaml` `rewards.rate_card` agrees with
the published rows row for row, and `provider_share_bps / 10000` and
`global_multiplier_ppm / 1000000` equal `rewards.provider_share` and
`rewards.global_multiplier`. `emit-coordinator-rate-card` prints the block the
source requires (`--from-source` projects classes from
`autotune-artifacts-source.json` while a class change is being authored).

### Steps

```bash
# 0. The previous signed release directory: origin/main's published feeds
#    and sidecars plus its release.json, tier2-catalog.json and trusted-keys.json.
PREV="$(mktemp -d)"; SRC="$(mktemp -d)"
git archive origin/main catalog/static catalog/autotune | tar -x -C "$SRC"
find "$SRC/catalog/static" -maxdepth 1 -type f -exec cp {} "$PREV"/ \;
cp "$SRC"/catalog/autotune/release.json "$SRC"/catalog/autotune/tier2-catalog.json \
   "$SRC"/catalog/autotune/trusted-keys.json "$PREV"/
[ ! -f "$SRC"/catalog/autotune/release.json.sig ] || cp "$SRC"/catalog/autotune/release.json.sig "$PREV"/

# 1. Author: a price change edits catalog/autotune/rate-card-source.json and
#    the matching rewards.rate_card rows of coordinator/dist/coordinator.yaml
#    (and acknowledged-pricing-moves.json when a served name changes rows):
python3 scripts/catalog-release.py emit-coordinator-rate-card

# 2. Restamp with a NEW release id (every cut, pricing or freshness, mints one):
python3 scripts/catalog-release.py restamp \
  --release-id <published-YYYY-MM-DD-name> --generated-at <YYYY-MM-DDTHH:MM:SSZ>

# 3. Generate, sign every feed and release.json, regenerate, verify:
AUTOTUNE_PREVIOUS_RELEASE_DIR="$PREV" scripts/resign-autotune-static.sh

# 4. Re-check against the previous release before opening the PR. Assemble the
#    new release the same way from the working tree, then:
python3 scripts/catalog-release.py verify --previous-release-dir "$PREV"
NEW="$(mktemp -d)"
find catalog/static -maxdepth 1 -type f -exec cp {} "$NEW"/ \;
cp catalog/autotune/release.json catalog/autotune/tier2-catalog.json catalog/autotune/trusted-keys.json "$NEW"/
[ ! -f catalog/autotune/release.json.sig ] || cp catalog/autotune/release.json.sig "$NEW"/
python3 scripts/catalog-release.py pricing-only-check --incoming "$NEW" --live "$PREV"   # pricing corrections
python3 scripts/catalog-release.py compare-live --incoming "$NEW" --live "$PREV" \
  --ledger catalog/autotune/release-ledger.json                                         # verdict "descends"
```

`pricing-only-check` passes only when the release differs from the previous
one in the credit rates of existing rate-card rows; a content cut fails it by
design and goes through the canary gates instead. The lane reruns both checks
against Pearl's live release under the lease.

`resign-autotune-static.sh` refuses a key file that is not mode 0600/0400 or
that does not derive the keyring's active/bridge public key for
`AUTOTUNE_STATIC_KEY_ID` (default `streamvc-autotune-static-v4`; key at
`~/.config/macprovider/keys/autotune-static-<ver>.private.base64` unless
`AUTOTUNE_STATIC_PRIVATE_KEY_PATH` is set). It signs with Swift CryptoKit
(`swift -e`, an operator Mac), verifies every signature it wrote before
replacing a sidecar, signs the final `release.json`, and ends with
`catalog-release.py verify`.

The market-peg evidence (`docs/research/openrouter-snapshots/`) is produced in
malibu-apple and is not in this repository: a market-pegged cut must pass the
`--market-*` inputs (and `verify --market-peg-dir`) explicitly, pointing at
that evidence.

A native-MTP admission binds a provider release by commit
(`native-mtp-admission-release.json` `source_commit`). Its mlx-swift-lm pin is
read from that commit's `phase3-binary/Package.resolved`; when the commit is
not in this repository, from
`catalog/autotune/bound-release-package-resolved/<commit>.json`. CI
(`scripts/check-bound-release-pins.py`) byte-compares every such copy with
malibu-apple's file at that commit. Rebinding to a new provider release adds
its copy in the same PR.

## malibu-apple baked catalog

The provider CLI ships a baked copy of the release. malibu-apple bakes it from
its own `phase3-binary/catalog/autotune/` and `phase3-binary/dist/static/`,
and its `verify` checks `AutotuneCatalog.generated.swift` against that copy.

**When.** Sync only after the lane has exited 0 for the release and it is
live on Pearl, not when the release PR merges here. Roll forward only: do not
revert a `malibu-apple` sync PR if a release is later rolled back on Pearl;
cut and ship the corrective release forward and sync `malibu-apple` once that
forward release is live.

**Why it is required.** malibu-apple's
`.github/workflows/verify-live-coordinator-release-rollout.yml` reads apple's
`phase3-binary/catalog/autotune/release-ledger.json` and refuses a live
catalog newer than that ledger records, so the sync must land before the next
provider-app release.

**How**, in **one** malibu-apple PR, from a clean checkout of the malibu-core
release commit `<core-sha>` (`$APPLE` is the malibu-apple checkout):

1. Copy the release files. The two trees hold the same files and
   subdirectories except `bound-release-package-resolved/`, which exists only
   here and is not copied:
   ```bash
   find catalog/autotune -mindepth 1 -maxdepth 1 -type f -exec cp {} "$APPLE/phase3-binary/catalog/autotune/" \;
   for d in snapshot-manifests testdata; do
     rm -rf "$APPLE/phase3-binary/catalog/autotune/$d"
     cp -R "catalog/autotune/$d" "$APPLE/phase3-binary/catalog/autotune/$d"
   done
   find catalog/static -mindepth 1 -maxdepth 1 -type f -exec cp {} "$APPLE/phase3-binary/dist/static/" \;
   rm -rf "$APPLE/phase3-binary/dist/static/keys"
   cp -R catalog/static/keys "$APPLE/phase3-binary/dist/static/keys"
   ```
   Then check nothing else differs:
   `diff -r --exclude=bound-release-package-resolved catalog/autotune "$APPLE/phase3-binary/catalog/autotune"`
   and `diff -r catalog/static "$APPLE/phase3-binary/dist/static"`.
2. Regenerate the baked Swift from the same commit (passing
   `CATALOG_RELEASE_BASE_REF=<core-sha>` so `verify` reads the ledger at that
   commit even on a detached checkout):
   ```bash
   CATALOG_RELEASE_BASE_REF=<core-sha> python3 scripts/catalog-release.py swift-generated \
     --output "$APPLE/phase3-binary/Sources/macprovider-cli/AutotuneCatalog.generated.swift"
   ```
   `swift-generated` runs `verify` first (pass `--previous-release-dir` as
   for `verify`) and writes nothing if the release does not verify.
3. Set `phase3-binary/catalog/malibu-core-source.txt` to `<core-sha>` (40 hex).
   malibu-apple's CI pins its catalog copy to that malibu-core commit once
   that check is in place.
4. Run malibu-apple's `scripts/catalog-release.py verify` before opening the PR.

malibu-apple's `catalog-release.py` does not accept a v2 manifest or the
`expires_at` / `sequence` fields. A release cut here with them cannot be
mirrored until malibu-apple's copy is updated to read them.

This checkout has no Swift tree, so `generate` never writes the Swift file.

## Window semantics

- `.previous-target` holds **at most 3** `releases/<id>` lines. Activation
  prepends the outgoing `current`, removes the incoming release, and dedupes.
  A fourth line makes the coordinator fail closed. `scripts/autotune_window.py`
  is the only writer.
- The window is a **retention and rollback rule, not a compatibility
  guarantee**. `SPEC-023-R010` row-continuity is the durable fix for older
  catalogs.
- **Coverage** comes from the coordinator's own admitted set. The live
  coordinator binary dry-loads the incoming release with the planned window
  (`--validate-autotune-release DIR --previous-target FILE`). Same-version
  restamps are scanned from the live `releases/`. Then
  `autotune_window.py coverage --admitted-json <verdict> --poolz-json <poolz>`
  compares that `admitted` list with the `(catalog_release_id,
  catalog_candidate_sha256)` pairs that connected providers advertise on
  `/poolz`. Exit 4 means a connected provider would be stranded. An
  unreadable `/poolz` or verdict is a refusal, not a pass. There is no Python
  re-implementation of admission.
- Overrides are for activations only, and each one is logged:
  - `CATALOG_WINDOW_OVERRIDE_REASON='<why>'`: activate although coverage
    reports uncovered providers. Used by the content lane and
    `deploy-station-vps.sh`.
  - `CATALOG_REGRESSION_OVERRIDE_REASON='<why>'`: runtime deploy over a
    `regression` verdict.
- Override log: `/var/lib/macprovider/catalog-window-overrides.jsonl` (root-only,
  append-only). Record kinds:
  - `content_lane_window_coverage`: content-lane coverage override (reason,
    uncovered, incoming, live, commit, ts).
  - `window_coverage`: runtime-deploy coverage override.
  - `renewal_coverage_loss`: renewal published with coverage lost or unknown
    (no override involved).
  - A regression override record has no `kind`. It carries `reason`,
    `incoming`, `live`, `tag`, and `commit`.

### Renewal coverage loss

Each freshness renewal (on demand since #1938) mints a new `release_id`. SPEC-023 §3.7.8
forbids rebinding an id to new bytes, so every renewal consumes one of the 3
retained `.previous-target` slots. A provider that has not restarted across 3
renewals falls out of the admissible set on the 4th renewal. It is rejected
`catalog_incompatible` at its next hello.

Before swapping `current`, the renewal reads `/poolz` on Pearl loopback and
runs `autotune_window.py coverage`. It takes the operator key from the running
coordinator's environment and never prints it. The renewal **always
publishes**, because an expired feed strands everyone. On loss it emits:

- `::warning title=Autotune renewal coverage loss::` in Actions;
- `"kind":"renewal_coverage_loss"` in
  `/var/lib/macprovider/catalog-window-overrides.jsonl`;
- a journald entry (`journalctl -t macprovider-renew`).

"Coverage unknown" means `/poolz` or the key was unreadable, so check coverage
by hand. Remedy: restart the listed providers onto the current feed. Do not
roll back the renewal.

## Applied-config identity

The coordinator writes `/run/macprovider/coordinator-applied-config.json`
(schema `macprovider.coordinator-applied-config.v1`) after every successful
boot or SIGHUP. The record holds the path and sha256 of `coordinator.yaml` and
of the overlay it actually applied. The content lane requires the on-disk
digests to equal that record, both at preflight and under the lease, because
its SIGHUP would otherwise also apply unrelated pending config edits.

`config_applied` NO_GO means one of:

- `applied identity unknown`: the record is missing or unparseable;
- `pending config edits not yet applied` / `pending overlay edits not yet
  applied`: someone edited the config without reloading it.

Fix: decide deliberately whether the pending edit should go live. Then either
SIGHUP or restart the coordinator on its own, confirm the reload in journald
and the new record, and rerun preflight. Alternatively, revert the on-disk edit.
Never let a catalog activation apply someone else's config change.

## Rollback failed

Exit 5 (`ROLLBACK INCOMPLETE`). The automatic rollback did not converge, so
Pearl may be serving the new release, the old one, or a mixed window.

**Pricing release** (`/opt/macprovider/.pricing-txn` exists): do not run the
steps below. They do not restore `coordinator.yaml`, and a hand swap of
`current` leaves a mixed yaml/card pair. Follow [Pricing txn](#pricing-txn).

1. **Freeze writers.** Make sure no operator restamp or revocation
   publish is running, and stop
   `malibu-station-updater.timer`. On Pearl, open and hold both locks,
   `/run/lock/malibu-station-updater.lock` and
   `/opt/macprovider/.coordinator-deploy.lock` (`flock -n`), for the whole
   procedure. If either lock is held, find the holder before you continue.
2. **Inspect the state.** Record the current target and the window:
   `readlink <root>/current`, `cat <root>/.previous-target`, and
   `ls <root>/releases/`. The script log names the prior target and window,
   and the new release directory.
3. **Journald.** Run `journalctl -u macprovider-coordinator --since <activation time>`
   and look for `autotune_feed_sighup_reload` (which `autotune_catalog_version`
   was loaded) and any `... reload rejected` line.
4. **Applied config.** Read `/run/macprovider/coordinator-applied-config.json`
   and confirm that its `source` and timestamps match the last reload you saw.
5. **Restore** to the prior release, in this order:
   - Write the prior window bytes from the log to a file (empty file when there
     was no window).
   - Swap `current` atomically: `ln -sfn <prior target> <root>/.current.rollback && mv -Tf <root>/.current.rollback <root>/current`.
   - Run `python3 -I <autotune_window.py> restore --root <root> --from-file <file> --expect-current <prior target>`.
   - SIGHUP the coordinator:
     `kill -HUP "$(systemctl show -p MainPID --value macprovider-coordinator)"`.
6. **Verify.** Journald shows `autotune_feed_sighup_reload` for the prior
   version. Coordinator-direct feeds and sigs are byte-equal to
   `releases/<prior>/`. `/v1/autotune-release` reports the prior release id.
   Then restart the canary onto the prior release.
7. Release the locks, and re-enable the updater timer.
   Leave the failed release directory in `releases/`. The next run refuses a
   directory name that already exists, so rename or remove it deliberately
   before any retry.

## Lease lost

Exit 6 (`LEASE LOST`). The Pearl lease ended while activation may have
started. **The state is unknown and was not rolled back. Do not rerun the
script**, because a rerun judges a half-known state as live.

**Pricing release**: the log adds `pricing: the journal at
/opt/macprovider/.pricing-txn is kept`. Do step 1 below, release the locks
again, then run `--recover-pricing-txn` ([Pricing txn](#pricing-txn)) instead
of deciding by hand.

1. Establish ownership. Confirm that no lease runner or activation process from
   the run survives on Pearl. Then take both Pearl locks yourself and hold them
   (as in [Rollback failed](#rollback-failed) step 1). If another deploy,
   renewal, or update holds a lock, wait for it and read its log first.
2. Establish the state: `current`, `.previous-target`, `releases/`, the
   journald reload events since the activation time, and the applied-config
   record.
3. Decide manually:
   - `current` is the prior release and the window is unchanged: nothing
     happened. Release the locks and rerun preflight.
   - `current` is the new release, and the reload plus evidence (a) and (b)
     hold on inspection: **roll forward**. Verify served bytes and
     `/v1/autotune-release`, check (c) and (d) by hand (canary admission, no
     new `catalog_incompatible`), then release the locks.
   - Anything else, or doubt: **roll back** with
     [Rollback failed](#rollback-failed) steps 5-7.

## Pricing txn

A pricing release keeps a root-only journal at `/opt/macprovider/.pricing-txn/`
(mode 0700) from its first mutation until it finalizes: `txn.json` (id,
phase, history, prior and candidate digests, the acknowledged verdict),
`prior-coordinator.yaml`, `candidate-coordinator.yaml`, `prior-window` (when
there was one), and `candidate-window`. While it exists, every writer of the
live `coordinator.yaml` or overlay refuses. Read it on Pearl without changing
anything:

```bash
sudo python3 -I /opt/macprovider/coordinator-pricing-recover status   # {"id": ..., "phase": ...}
sudo cat /opt/macprovider/.pricing-txn/txn.json
```

| Phase | Meaning |
| --- | --- |
| `prepared`, `mutating`, `hup-intent`, `verifying` | forward publish in flight or abandoned |
| `verified` | candidate proven live; finalize pending |
| `rolling-back` | rollback in flight or abandoned |
| `rolled-back` | prior proven live; finalize pending |
| `restored-unverified` | prior pair restored on disk, not yet proven live (below) |

The helper's own exit codes: 0 ok or nothing to do; 1 refused before changing
anything; 3 state mismatch (compare-and-swap refused, nothing further
changed); 4 the coordinator is down or still booting, so nothing could be
proven yet (journal kept; not a foreign write); 5 stopped with the journal
kept.

### Recover an abandoned journal

First confirm no lane process from the run survives (on the operator machine,
and no lease runner on Pearl). Do not hold the Pearl locks yourself: the
command takes the lease.

```bash
scripts/catalog-content-release.sh --recover-pricing-txn
```

Run it from a clean checkout whose
`coordinator/dist/coordinator-pricing-recover` is byte-equal to the
installed `/opt/macprovider/coordinator-pricing-recover`; otherwise it stops
with `the installed ... is not this tooling's reviewed copy`. It acts on the
journal only:

- `verified` / `rolled-back`: re-hashes the on-disk state (full
  `verify-directory`, expired Tier-2 allowed) against the candidate or prior,
  then finalizes. No SIGHUP.
- `restored-unverified`: repeats the prior restore (idempotent), accepts a
  matching boot record or sends one SIGHUP, and finalizes on proof.
- Any other phase: rolls back to the prior pair by compare-and-swap (yaml,
  then `current`, then window). If the coordinator runs, it waits for it to be
  ready (active + `/healthz`, up to `CATALOG_COORDINATOR_READY_SECONDS`), sends
  one SIGHUP, and finalizes only when an applied-config record loaded after it
  has the prior config, rate-table, and signed-card digests and the
  coordinator serves the prior card bytes. It never signals a booting
  coordinator (a SIGHUP before its handler is installed would kill it).
  Recovery never rolls forward: rerun the pricing release afterwards.
- Coordinator not running: restores the disk, sets `restored-unverified`, and
  stops (exit 5). Start the coordinator; the closer finalizes.

Exit 0: resolved, or no journal. Exit 5: stopped, journal kept. The helper's
log line says why:

| Line | Meaning | Action |
| --- | --- | --- |
| `coordinator-pricing-recover: refused: ...` | refused before changing anything | fix the named cause, rerun |
| `coordinator-pricing-recover: coordinator not ready: ...` (helper exit 4; the lane logs `recovery WAITING`) | the coordinator is stopped or still booting (e.g. SQLite WAL recovery after a crash takes minutes). Nothing is wrong on disk | get it running; once `curl -fsS http://127.0.0.1:8444/healthz` answers, rerun `--recover-pricing-txn` |
| `coordinator-pricing-recover: state mismatch: ...` | yaml, `current`, window, or overlay is neither the journal's prior nor candidate | [State mismatch](#state-mismatch) |
| `coordinator-pricing-recover: STOP: ...` | restored on disk but not proven live, or a journal file is missing or corrupt | read the reason; get the coordinator running; rerun |

### State mismatch

Something wrote outside the guard (a pre-#1693 deploy tag, a hand edit, an
overlay edit). Nothing further was changed. A coordinator that is still booting
is never reported here: that is `coordinator not ready` (exit 4) above, and
needs no repair.

1. Freeze writers as in [Rollback failed](#rollback-failed) step 1.
2. Compare each item with `txn.json`: `sha256sum /opt/macprovider/coordinator.yaml`
   with `prior.yaml_sha256` / `candidate.yaml_sha256`;
   `readlink /opt/macprovider/autotune/current` with `prior.current` /
   `candidate.current`; `sha256sum /opt/macprovider/autotune/.previous-target`
   with `prior.window` / `candidate.window`; the overlay with `overlay`. Find
   the writer in journald and the deploy logs.
3. Put each mismatching item back to the journal's prior: yaml from
   `/opt/macprovider/.pricing-txn/prior-coordinator.yaml` with the recorded
   `yaml_uid`, `yaml_gid`, and `yaml_mode` (decimal in `txn.json`; 420 is
   0644); window from `prior-window` (or remove it when `prior.window.present`
   is false); `current` to `prior.current`; revert the overlay edit.
4. Release the locks and rerun `--recover-pricing-txn`, or start the
   coordinator if that is what was blocked.

### Coordinator start blocked

`macprovider-coordinator-deploy-recovery.service` (required by the
coordinator) runs `coordinator-pricing-recover --pre-start` first, then
`coordinator-deploy-recover --pre-start`. With a journal and the lock set
free, pricing pre-start finalizes a `verified` / `rolled-back` journal after a
bytes-only check, or restores the prior pair on disk and sets
`restored-unverified`. A held lock set means a live holder: pre-start skips,
and a boot on a mixed pair fails rate-card parity closed (an outage, never
mis-billing). Read `journalctl -u macprovider-coordinator-deploy-recovery`:

- `coordinator-pricing-recover: state mismatch`: [State mismatch](#state-mismatch),
  then `sudo systemctl start macprovider-coordinator`.
- `coordinator deploy rollback snapshot AND pricing transaction journal ...
  present; not restoring either`: the deploy-and-pricing conflict below.

### Deploy-and-pricing conflict

A coordinator deploy rollback snapshot (`/opt/macprovider/.coordinator-deploy-rollback/`)
and a pricing journal both exist. Deploy pre-start recovery refuses to restore
either, so the coordinator does not start. The guarded tools cannot create
this state (the content lane refuses on a deploy snapshot; the deploy refuses
on a journal), so a pre-#1693 deploy tag or a hand change ran during a pricing
transaction. Two operators; never rename the journal or edit the snapshot by
hand.

1. **Freeze.** Make sure no operator restamp or revocation
   publish is running, and stop
   `malibu-station-updater.timer`. Do not take the Pearl locks yourself:
   the command in step 3 takes and holds them. Leave the coordinator stopped.
   Delete neither the snapshot nor the journal.
2. **Record.** Save `txn.json`, `ls -la /opt/macprovider/.coordinator-deploy-rollback/`,
   and the command's output from step 3 in the rollout issue.
3. **Resolve the deploy snapshot:**
   ```bash
   sudo python3 -I /opt/macprovider/coordinator-pricing-recover --resolve-deploy-conflict
   ```
   It takes the lock set (updater lock, then deploy lock, validated as every
   writer does) and holds it throughout. It refuses (exit 1, nothing changed)
   unless all of these hold: the coordinator is stopped; the snapshot is
   complete and uncommitted; its `coordinator.yaml`, `catalog-current-target`
   and `catalog-previous-target` are together exactly the journal's prior
   pair or exactly its candidate pair (a `verified` journal accepts only its
   candidate, a `rolled-back` one only its prior); its overlay is the
   journal's; it deletes no release the journal names; and its coordinator
   binary carries per-generation pricing. Then it sets the journal aside
   (`.pricing-txn.conflict-held.<pid>.<start>`), runs
   `coordinator-deploy-recover --recover-under-global` under its own locks
   (no restart, no second lock acquisition), and puts the journal back on
   every exit path, including an interrupt. Last, it checks that the
   coordinator is still stopped, the disk is exactly the chosen journal
   pair, `/opt/macprovider/coordinator` carries per-generation pricing, and
   the pricing helper, shell guard, closer unit, recovery unit and guard
   drop-in are byte-identical to before. It never starts a unit.

   | Result | Action |
   | --- | --- |
   | exit 0, `{"resolved": ..., "stopped_sidecar_timers": [...]}` | step 5 |
   | exit 1 `refused: ... not one coherent journal pair` (mixed or foreign), overlay differs, deletes a journal release, or the snapshot binary lacks per-generation pricing | stop; escalate with the recorded state. Never start the coordinator on a hand-assembled pair |
   | exit 1 `refused: the coordinator must be stopped` | `sudo systemctl stop macprovider-coordinator`, rerun step 3 |
   | exit 1 `refused: the lock set ... is held` | find the holder (a lane lease, deploy, or updater run) and wait for it; rerun |
   | exit 5 `... failed (rc=N)` | journal restored, snapshot kept. Fix what `coordinator-deploy-recover` logged; rerun step 3 |
   | exit 5 `interrupted (...)` | deploy recovery was stopped; journal restored. Rerun step 3 |
   | exit 5 `... lacks per-generation wholesale pricing; do not start it` or `changed pricing recovery files` | step 4 |
   | exit 5 `the coordinator started during deploy recovery` | stop it, then step 5 |
   | exit 5 `the disk is not the journal's ... pair` | [State mismatch](#state-mismatch) |

   If the command is killed outright (SIGKILL, host crash), the journal can
   remain set aside. Rerun step 3 first: it puts the journal back before
   anything else (so does the next coordinator pre-start). Until then the
   deploy script, the Pearl updater, the Tier-2 watchdog and the content lane
   refuse; the shell-guard tools (Tier-2 activation, renewal) do not, which is
   why step 1 freezes them.
4. **Reinstall the #1693 runtime by hand** (only when step 3 said so). The
   deploy script refuses while the journal exists, so two operators copy the
   files from the enabling (or a later) signed tag's release and checkout,
   verifying each sha256 against the tag first: `coordinator-linux-amd64` to
   `/opt/macprovider/coordinator`, and any file step 3 named
   (`coordinator-pricing-recover`, `coordinator-config-guard.sh`,
   `macprovider-coordinator-pricing-close.service`,
   `macprovider-coordinator-deploy-recovery.service`,
   `macprovider-coordinator.service.d/10-deploy-transaction-guard.conf`), each
   with `install -o root -g root` and its release mode; then
   `systemctl daemon-reload`. Do not start the coordinator.
5. **Pricing recovery.** The journal is visible again. Start the coordinator:
   its pre-start takes the journal on (restores the prior pair, or finalizes a
   `verified` / `rolled-back` one) and the closer finalizes
   ([`restored-unverified`](#restored-unverified)). Or run
   `--recover-pricing-txn` first. Once the coordinator is healthy, start the
   timers listed in `stopped_sidecar_timers` (deploy recovery under the
   global lock leaves sidecars stopped; check the migration-019 note in
   `coordinator-deploy-recover` before `stats-inventory-sync`).
6. Unfreeze: re-enable the updater timer.

### Closer failure alert

`macprovider-coordinator-pricing-close.service` runs after every coordinator
start (the coordinator's guard drop-in `Wants=` it) and is a no-op unless the
journal is `restored-unverified`. Without holding the lock set it waits for a
coordinator started after the restore (in this boot) to answer `/healthz` and
to write a `source=boot` applied-config record (bound to the boot id and the
restore nonce) with the prior config, rate-table, and signed-card digests and
the prior served card bytes. It waits in 8 windows of 900 s: a boot slower
than one window (after an unclean shutdown SQLite WAL recovery can take many
minutes) raises the alert unit once per window and keeps waiting, so the
journal closes itself when the coordinator is up. Then it takes the lock set
(up to 300 s), re-proves the pair and finalizes.

After the last window it fails and `OnFailure=` starts
`malibu-station-updater-alert@macprovider-coordinator-pricing-close.service.service`
(the same unit it starts after each window). Causes: the coordinator did not
boot; the lock set stayed held; the restore was made in an earlier boot; or
the boot record does not match the prior. It retries by itself on the next
boot (pre-start re-stamps the restore, the closer runs again). Action:
`journalctl -u macprovider-coordinator-pricing-close -u macprovider-coordinator`,
get the coordinator running, then run `--recover-pricing-txn`.

### `restored-unverified`

The prior yaml, `current`, and window are back on disk, checked by digest,
but no live evidence has proven them yet. Billing is safe: the coordinator can
only have booted the prior pair (parity-valid) or failed parity closed. The
transaction is not over: the journal still exists, so deploys, renewal, the
updater, the Tier-2 scripts, the content lane, and manual SIGHUPs keep
refusing until the closer or `--recover-pricing-txn` finalizes it. A
coordinator restart in this phase repeats the restore idempotently.

### Lease loss

Confirmed lease loss never rolls back a pricing release from a separate
session. The lane exits 6 and keeps the journal. Once the lock set is free,
run `--recover-pricing-txn`. An interrupt or deadline while the lease is still
provably held rolls back in-lane (exit 71, 4, or 5).

### Other writers: exit 75 and 76

Every writer of the live `coordinator.yaml` or overlay (coordinator deploy,
host updater, Tier-2 activation and enforcement scripts and watchdog, deploy
recovery, freshness renewal, content lane) uses
`scripts/lib/coordinator-config-guard.sh` (Python:
`scripts/lib/coordinator_config_guard.py`): it takes the updater lock, then
the deploy lock, and refuses while a journal exists.

| Code | Meaning | Action |
| --- | --- | --- |
| 75 | refused: `refusing: pricing transaction journal present at /opt/macprovider/.pricing-txn`; nothing written | resolve the journal, rerun the writer |
| 76 | pre-start callers only: a journal exists | nothing of its own to restore: no-op; its own snapshot too: [Deploy-and-pricing conflict](#deploy-and-pricing-conflict) |

`deploy-station-vps.sh` aborts with exit 12 and the same message; the content
lane is NO_GO on `pricing_txn_absent`. Manual SIGHUPs and hand config edits
(including the payout runbook's SIGHUP step) check
`test -e /opt/macprovider/.pricing-txn` first and do not proceed while it
exists.

### Pricing runtime floor

`/opt/macprovider/.pricing-runtime-floor` (root, 0644: `commit=<release
commit>`, `written_at=<UTC>`) marks that pricing corrections are enabled. The
first pricing release writes it in `coordinator-pricing-recover begin`, before
its journal and so before any pricing mutation: from that transaction's
SIGHUP on, requests can bill at a new rate generation even if it later rolls
back. Nothing removes it.

Once it exists, wholesale history spans more than one rate generation. A
coordinator without #1693 prices every historical row at the current table
and re-prices that history (`SPEC-005` I5). The floor is enforced by:

- `deploy-station-vps.sh`: it probes the incoming binary right after the lease
  (before step 0a), and the live one, this deploy's rollback target, after
  step 0a and before its own first mutation. Either failing aborts with exit
  12 and `PRICING RUNTIME FLOOR: refusing: ...`. Deploy a tag carrying #1693. A pre-#1693 live binary
  means the operator rule below was broken: stop and escalate; do not run a
  wholesale statement until a #1693 coordinator is live again.
- `coordinator-deploy-recover` (pre-start, watchdog, step 0a): it refuses to
  restore a snapshot coordinator binary without #1693 (`pricing runtime floor
  (...): the rollback target coordinator lacks ...`) and preserves the
  snapshot, so the coordinator does not start. Two operators: replace
  `/opt/macprovider/.coordinator-deploy-rollback/coordinator` with the
  enabling (or a later) signed release's `coordinator-linux-amd64` after
  checking its sha256, then run `coordinator-deploy-recover --recover`. If the
  snapshot's config does not load on that binary, escalate.
- The Pearl updater: `apply` refuses (`PricingRuntimeFloorRefused`) before
  any mutation when the candidate or the installed coordinator (its rollback
  target) lacks #1693.
- `--resolve-deploy-conflict`: refuses a snapshot binary without #1693 and
  stops if one is installed after deploy recovery.

A capable binary is one whose `--validate-autotune-release` accepts
`--expect-base-equivalent`: run on nonexistent paths it prints the JSON
verdict (with `model_resolutions`) and exits 1; an older one rejects the flag
(exit 2).

**Operator rule.** After enablement, never deploy a pre-#1693 tag. Its deploy
script predates the marker and cannot enforce the floor, so this rule is the
only guard: before a deploy from any tag older than the enabling release, run
`test -e /opt/macprovider/.pricing-runtime-floor` on Pearl, and do not deploy
it if the marker exists. Pre-#1693 tags also lack the journal check, the
writer guard and the pricing recovery units; never run one while a journal
exists either.

**If a pre-#1693 deploy script ran anyway** (even one that aborted, e.g. on
connected providers): its step 1 has already reinstalled its own
`macprovider-coordinator-deploy-recovery.service` (no
`coordinator-pricing-recover --pre-start` line), `coordinator-deploy-recover`
and guard drop-in (no `Wants=` of the closer). Pricing recovery is then
silently disabled: an abandoned journal would no longer be restored before
boot or closed after it. Detection: the next pricing preflight or
`--host-check` is NO_GO `pricing_host_state` with `pricing recovery
DISABLED: ...`, and a #1693 coordinator logs `"event":"pricing_recovery_wiring_missing"`
at ERROR on every boot and SIGHUP while the floor marker exists. Fix: re-run
steps 1-4 of [Enabling rollout](#enabling-rollout-once) from a tag whose
release ledger carries the LIVE catalog release, then `--host-check` until it
passes. Do not run a pricing correction, and avoid coordinator restarts, until
then.

Which tag. Before any pricing correction ran, the enabling tag works. After
one, it does not: the live release is the correction's (or a renewal of it),
which the enabling tag's ledger predates, so `deploy-station-vps.sh` aborts at
compare-live with `catalog regression — live release ... is neither
equivalent ... nor in this tag's release ledger`, before any mutation. Use a
tag at or after the commit of the live release instead: at that commit the
tag's release is the live content (`equivalent`), and later tags carry it in
their ledger (`descends`). To find it:

```bash
live="$(ssh pearl "python3 -c 'import json;print(json.load(open(\"/opt/macprovider/autotune/current/release.json\"))[\"release_id\"])'")"
c="$(git log --format=%H -1 -S"$live" origin/main -- catalog/autotune/release.json)"
git tag --contains "$c" --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n 1
```

For a renewal re-id of the correction on Pearl (`release_id` in no commit),
search for the correction's id from `.previous-target` or the pricing lane's
output instead. If no signed tag contains the commit yet, cut one through the
normal release process first; that tag is then the runtime floor's minimum.

Never use `CATALOG_REGRESSION_OVERRIDE_REASON` here. It activates the tag's
older release, whose rate rows predate the correction: it would roll live
prices back outside the pricing lane's journal, and under
`CONFIG_MODE=preserve-live` pair the live yaml's corrected `rate_card` with
the older signed card, which the coordinator's parity check rejects on the
restart. Once the floor marker exists, `deploy-station-vps.sh` refuses the
override whenever the tag's rate rows differ from the live release's
(`refusing CATALOG_REGRESSION_OVERRIDE_REASON: the pricing runtime floor
exists ...`). A content-only regression with equal rate rows keeps the
logged override.
