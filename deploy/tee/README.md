# TEE staging: gateway + tee-router in a Phala Cloud TDX CVM

Staging deployment of the Malibu `gateway` and the enclave `tee-router` inside
one Intel TDX CVM on Phala Cloud (dstack OS 0.5.9 or later). The coordinator
stays remote and is reached over HTTPS at `<coordinator-link-host>`.

This is a staging setup. See [What is and is not measured](#what-is-and-is-not-measured)
and [Known limits](#known-limits).

## Files

| File | Purpose |
|---|---|
| `Dockerfile.gateway` | Static gateway (`CGO_ENABLED=0`, pure-Go sqlite) on distroless `static-debian12:nonroot`. Same flags as `gateway/scripts/build-linux.sh`, with `-X main.version=<image-inputs-id>`. |
| `Dockerfile.tee-router` | Static `zdr_ramonly` tee-router, built with exactly the flags of `gateway/scripts/build-tee-router.sh`. The Dockerfile itself does not run the ZDR gate; only images produced by `build-images.sh` are gated. |
| `build-images.sh` | `build [--source <commit>]`: builds both images from that commit's input blobs (default HEAD), gates the tee-router binary, optionally checks determinism. `pins --base <rev>`: checks the pinned image-source-commit is on the base's first-parent chain, clones it and runs ITS OWN `build-images.sh build`, then requires digests and proof to equal the pins (`--compose-from <commit>` reads the pins of another commit). `check-public`: anonymous pull of the pinned digests. `push` (after `docker login`, HEAD only): pushes by digest (a cache hit of the gated build), re-gates the pushed binary, then tags `inputs-<image-inputs-id>`. Called by the `ci.yml` job `tee-images` (`build`, `pins`) and by `.github/workflows/tee-images.yml` (`build`, then `push`). |
| `image_inputs.py` | Defines the image inputs, the content-derived `image-inputs-id`, the build-context export, the fixed `SOURCE_DATE_EPOCH`, the pins (image-source-commit check and comparison), CI change detection and the build state (tests: `scripts/tests/test_tee_image_inputs.py`). |
| `buildkit-image.txt` | The pinned BuildKit image. `build-images.sh` creates its builder from it; it is an image input. |
| `verify_app_compose.py` | Runs from the `origin/main` tip and checks a deployed `app_compose.json` against `--commit X`, read as git objects only after X is proven reviewed (on `origin/main`'s first-parent chain, `ci-required` green) and passes `--require-pinned`; prints `compose_hash` (tests: `scripts/tests/test_verify_app_compose.py`). |
| `docker-compose.staging.yaml` | The measured compose file: services `config-init`, `netns`, `caddy`, `db-import`, `gateway`, `tee-router`, and the gateway config and Caddyfile templates. |
| `DB-IMPORT.md` | Runbook for the one-time encrypted `gateway.db` import that the `db-import` service runs (see [One-time database import](#one-time-database-import-db-import)). |
| `pre-launch.sh` | The measured `pre_launch_script`. It installs `security/confinement/gateway-tee.seccomp.json` (embedded byte for byte) at `/dstack/malibu-confinement/` and stops the launch unless its sha256 matches. |
| `phala.toml` | Phala CLI project file: the compose file, the env file name, `public_logs = false`, `public_sysinfo = false`, `public_tcbinfo = true`, and the port policy. |
| `../../.dockerignore` | Allowlist build context: only `gateway/`, `ehbp/`, `relayblind/` and `ss58/`, minus local state, configs and secrets. |
| `../../scripts/check_tee_compose.py` | Exact-match checker. It holds the canonical text of the compose file and `pre-launch.sh` and the canonical `phala.toml` document; only the pin fields and the derived seccomp profile and hash may differ, so any deployment change must change the checker in the same diff. A second layer re-checks the security invariants and compares the config-init script and `pre-launch.sh` with texts it regenerates from their parts. It also checks that this README quotes the current profile sha256, lists exactly the compose file's env names and lists exactly the pinned images below. Measured texts must be printable ASCII plus newline, and the Caddyfile may use only whole-line `#` comments and no quotes, backticks, heredocs or backslashes, so the checker reads it the way Caddy does. It reads every file with no-follow: a symlink is refused (`--print-expected pre-launch|hash|canonical-compose` prints regenerated texts). Mutation tests are in `scripts/tests/test_check_tee_compose.py`. It runs in the `ci-required` job `tee-compose-check` and in `tee-images.yml`. |
| `requirements-check.txt` | PyYAML for the checker in CI, pinned by version and sha256 (`pip install --require-hashes`). |

Pinned inputs:

- `golang:1.26.12-bookworm@sha256:d82c8c8d…`
- `gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872…`
- `caddy:2.11.9-alpine@sha256:fc9cbc10…` (linux/amd64 manifest)
- `registry.k8s.io/pause:3.10.1@sha256:e5b941ef…` (linux/amd64 manifest)
- BuildKit `moby/buildkit:buildx-stable-1@sha256:baf6138e…` (`buildkit-image.txt`)

## Request path and client IP

```
client --TLS--> Phala gateway --PROXY v2 + plain HTTP--> caddy :8080 (published, pp = true)
  --> gateway 172.30.250.3:9443 (trusts X-Forwarded-For only from caddy and caddy-ops)
  --> tee-router 127.0.0.1:18443 (same network namespace)
  --> staging and standby: TEE_ROUTER_UPSTREAM_URL (https, chosen by env, NOT attested)
      prod: a backend tee-router attests itself ("Attested upstream" below)
```

- The Phala gateway terminates TLS. With `pp = true` it prepends a PROXY v2
  header that carries the client address. The gateway binary cannot parse
  PROXY protocol, so Caddy sits in front of it.
- Caddy's `proxy_protocol` uses `fallback_policy require`, so a connection
  without the header is refused.
- Caddy trusts no proxies. It *sets*
  `X-Forwarded-For` / `X-Real-IP` to the PROXY-reported address and never
  appends to a client-sent value.
- `proxy.trusted_cidrs` is exactly the fixed addresses of `caddy`
  (172.30.250.2, the public listener) and `caddy-ops` (172.30.250.5, the
  instance origin on `:8080`). Both run as uid 65532.

### Start and stop order (readiness gate)

- **Start.** A small supervisor in the `caddy` service starts Caddy once the
  gateway answers `/readyz` on `172.30.250.3:9443`: it is the primary, takes
  new work and its database answers. Until then nothing listens on `:443`.
  `caddy-ops` serves `:8080` in every role and does not wait.
  - With two replicas of the app, the Phala gateway races connects across
    them, so a booting or standby CVM that is not listening never receives a
    connection.
- **Giving up the role.** The supervisor asks `/internal/front-door` once a
  second. On `closed` (a demote-reset has begun) it stops Caddy, which closes
  the listener at once and finishes open requests, for up to
  `grace_period 3720s`, which is longer than any answer. A fenced, slow or silent
  gateway keeps its listener.
- **Stop.** Caddy depends on the gateway, so compose stops Caddy first:
  1. Caddy's listener closes at once, and new connections go to another
     replica.
  2. Requests already in flight have 60 s to finish through the gateway,
     which is still running (prod: the supervisor's limit; staging:
     `grace_period 60s`).
  3. Then the gateway gets SIGTERM and runs its own drain.
  Each service stays inside its own `stop_grace_period: 75s`.
- The gateway depends on tee-router, so tee-router stops last. It keeps
  serving sealed requests until the gateway has exited.
- `scripts/check_tee_compose.py` pins the wait command, both dependencies and
  the grace period in both compose files.

Limits of the gate:

- **Published ports.** Docker publishes the ports as soon as the container
  starts, even while Caddy is still waiting. This was measured with two
  replicas of a test app:
  - the Phala gateway's connect race skipped the replica whose port was
    published with nothing listening, refusing no requests;
  - traffic spread across both replicas only once its process listened.
- **Stop order.** The order holds when the platform stops the app through
  compose, which is what an in-place update (`phala deploy --cvm-id`) does.
  Measured:
  - the front container got SIGTERM first;
  - the container behind it got SIGTERM only after the front had exited;
  - the platform waited longer than the 75 s stop grace before killing.
- **`phala cvms stop` is a power-off.** It sends no SIGTERM to any container:
  there is no drain and no stop order, and in-flight requests are cut when the
  VM goes down. Never use it to take a serving CVM out of rotation.
- **Stop time.** The worst-case ordered stop is Caddy's 60 s, then the
  gateway's drain. Caddy closes a request still running at 60 s. WebSockets
  (`/ws/provider`) close when Caddy stops, and providers reconnect.
- **tee-router must start.** The gateway waits for the tee-router container
  to start, so if compose cannot start tee-router at all, the gateway and
  Caddy stay down too. A tee-router that starts and later crashes does not
  block them.
- **Boot only.** If the gateway crashes after Caddy has started, Caddy keeps
  listening and answers 502 until the gateway is back.
- **Routes outside the gateway.** `/ws/provider`, `/_relay/*`,
  `/v1/stats/router.json` and `/v1/verify/models.json` go straight upstream,
  but they also wait for the gateway. A gateway that cannot boot keeps them
  down on that CVM.
- **tee-router readiness is not checked.** Caddy cannot reach tee-router's
  loopback listener. Sealed requests can fail for the few seconds tee-router
  needs to start after the gateway is up.
- **The wait has no limit and logs nothing** (logging driver `none`). A
  gateway that never becomes healthy shows up only as a CVM that refuses
  connections.

### Shared network namespace (`netns`)

`validateRouterBackendURL` (`gateway/internal/config/config.go`) accepts
`ehbp_upstream_url` only as `https://` or as plain `http://` to a loopback
address. `http://tee-router:18443` fails `gateway -check`.

A digest-pinned `pause` container, `netns`, owns the `edge` network address
172.30.250.3. `gateway` and `tee-router` both use `network_mode: service:netns`:

- tee-router listens on `127.0.0.1:18443`;
- the gateway binds `172.30.250.3:9443`;
- either one can restart without leaving the other on a dead namespace.

No Go changes were needed.

## What is and is not measured

`compose_hash = sha256(app-compose.json)`. That JSON contains
`docker_compose_file` (this compose file, byte for byte), `pre_launch_script`
(`pre-launch.sh`, byte for byte), `port_policy`, `allowed_envs` (env var names)
and platform fields.

**Measured:**

- services, images (by digest), hardening and mounts;
- the gateway config template and the Caddyfile;
- the config-init renderer;
- the seccomp profile and its hash;
- the port policy;
- the *names* of the `${VAR}` references.

**Not measured:**

- the values of every env var:
  - all secrets;
  - `GATEWAY_PUBLIC_BASE_URL`, `COORDINATOR_BUYER_URL`,
    `COORDINATOR_OPERATOR_URL`, `ROUTER_BACKEND_BASE_URL` and
    `TEE_ROUTER_UPSTREAM_URL` (staging and standby only);
  - the bytes of the prod upstream policy and the registry login (the policy's
    sha256 is measured);
  - `MACPROVIDER_GATEWAY_PEER_URL` (production). The peer key is pinned, so a
    wrong value cannot reach a foreign gateway, but it makes the peer look
    unreachable;
  - `TEE_STAGING_MODEL_ID` and `TEE_STAGING_UPSTREAM_MODEL_ID`;
  - the optional `DB_IMPORT_URL`, `DB_IMPORT_KEY` and `DB_IMPORT_SHA256`
    (the imported database is not measured; see
    [DB-IMPORT.md](DB-IMPORT.md)).

  These endpoints are configured per deployment through encrypted env vars.
- **The `tee` boundary.** tee-router decrypts EHBP requests inside the CVM
  and forwards them over TLS to `TEE_ROUTER_UPSTREAM_URL`, an env-configured
  endpoint outside the CVM. (On prod, attested-upstream mode replaces this with
  a verified backend; see "Attested upstream" below.) The `tee` boundary covers
  EHBP decryption inside the CVM (pending decision-log entry in `docs/decision-log.md`).
- The rendered `gateway.yaml` / `Caddyfile`: config-init derives them from
  the measured templates. Endpoint and model values must be a single line and
  match `^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$` or
  `^[A-Za-z0-9._/:-]{1,128}$`, or config-init fails and nothing starts. The
  templates contain no `$`, so compose interpolation never touches them, and
  config-init fills the quoted `@@NAME@@` placeholders.

## Hardening and how it differs from the confinement overlay

`gateway` and `tee-router` carry every setting of
`security/confinement/malibu-core-tee.compose.confinement.yaml` (where
`macprovider-gateway` is our `gateway`). `config-init`, `netns`, `caddy` and
`db-import` get the same baseline:

- `read_only`, `cap_drop: [ALL]`, `no-new-privileges`, private IPC;
- a PID limit and a `core` ulimit of 0;
- `logging: driver: none`.

The checker enforces all of this as an allowlist. Documented exceptions:

1. **tee-router seccomp: applied.** `pre-launch.sh` writes the repo profile to
   `/dstack/malibu-confinement/gateway-tee.seccomp.json` and checks its sha256
   (`c01ac14c46d0058f8e4dfedd410f307f70db977216c51ec5fd372205103648ce`).
   Every step (mkdir, write, chmod, mv) fails closed, and the sha256 is
   checked again on the installed file after the move.
   tee-router uses `security_opt: seccomp:` with that path.
   `TEE_ROUTER_CONFINEMENT_HASH` is set to that sha256: the same definition as
   `security/confinement/README.md` (`sha256sum` of the profile file), which
   tee-router binds into TDX `report_data`. The profile allows `clone` only
   without namespace flags (`CLONE_NEWNS|NEWUTS|NEWIPC|NEWUSER|NEWPID|NEWNET|NEWCGROUP`,
   the same mask as Docker's default profile) and makes `clone3` return
   `ENOSYS`, so callers fall back to `clone`. The Go runtime creates threads
   with `CLONE_VM|FS|FILES|SIGHAND|SYSVSEM|THREAD` only; tee-router is pure Go
   (`CGO_ENABLED=0`) and does not fork.
2. **gateway seccomp: Docker's default profile.** `gateway-tee.seccomp.json`
   is the tee-router profile; it omits `pwrite64`, `fsync`, `fdatasync`,
   `ftruncate`, `mkdirat`, `unlinkat` and `renameat`, which SQLite (WAL mode)
   and the settlement journal (`os.MkdirAll`, probe file removal) use. A
   gateway-specific profile is a planned to-do.
3. **networks:** `network_mode: service:netns` replaces the overlay's
   networks. No `llama-server` runs here.
4. **Profile install order** (dstack design): `pre_launch_script` runs after
   dockerd starts. A container keeps the profile it was created with, and
   `docker compose up` creates tee-router only when the profile file exists.

tee-router runs from RAM only: read-only rootfs, tmpfs only on `/tmp`, no key
file (the HPKE identity is generated in memory). Its only mount is the
read-only bind of `/var/run/dstack.sock`, used for TDX quotes; no other
service mounts it. The gateway database
(`/var/lib/malibu-gateway/gateway.db` plus `settlement-journal/`) lives on
the named volume `gateway-data`, on the KMS-encrypted disk.

`config-init` is a one-shot container that runs from the pinned Caddy image
with a read-only rootfs, no network and no capabilities. It writes only to the
`staging-config` volume, which is mounted read-only into `caddy`, `db-import`
and `gateway`.
Compose's `configs: content:` is not used because Compose refuses it for
`read_only` services. `caddy` and `gateway` depend on config-init with
`condition: service_completed_successfully` and `restart: true`, so a re-run
of config-init (new env values) restarts them on the new config.

### One-time database import (`db-import`)

`db-import` runs `gateway -config /etc/malibu/gateway.yaml -import-db` as a
one-shot (`restart: "no"`) before the gateway on every boot; the runbook is
[DB-IMPORT.md](DB-IMPORT.md).

- **Image:** the gateway's pinned image, through the YAML alias
  `*gateway_image` (one pin; the checker requires the two to be equal).
- **Mounts:** `staging-config` read-only (the gateway config, for
  `storage.db_path`), and `gateway-data` read-write at the gateway's path; no
  host path, and no dstack socket.
- **Env:** only the three optional import values as `${NAME:-}` (the only
  `:-` references the checker accepts, and only in this service). No gateway secret:
  the step reads only `storage.db_path` (and `storage.driver`) from the
  config and resolves none of its `env:` secrets.
- **Network:** `edge` at 172.30.250.4, for the outbound https download; no
  ports, not in the `netns` namespace.
- **Order:** it depends on config-init (`service_completed_successfully`), and
  the gateway depends on it with `condition: service_completed_successfully`
  (no `restart: true`), the same Compose mechanism that already orders
  config-init before caddy and the gateway. On a clean boot this ordering
  keeps the gateway down when the import fails. Later boots need nothing
  from the step, so an unclean shutdown where dockerd restarts the gateway
  (`unless-stopped`) before compose runs `db-import` is harmless.
- **Not measured:** dstack 0.6 lets no app extend RTMR3, so the attestation
  proves the compose and the import code but does not identify the imported
  database (DB-IMPORT.md). The staging lockdown does not depend on it.

A normal deploy leaves the three import values empty: the step then imports
nothing and exits 0; it only clears its own leftover files (temp files, marker, an old boot proof).

## Required environment (names only)

The values go in the untracked `.env.staging` and reach the CVM as encrypted
env vars.

- **Secrets:**
  - `COORDINATOR_OPERATOR_KEY`;
  - `COORDINATOR_SERVICE_TOKEN` (must differ from the operator key);
  - `COORDINATOR_PAYOUT_TOKEN` (optional, `${NAME:-}`): the separate
    credential for the coordinator seller-ledger and account payout routes,
    equal to the coordinator's `auth.gateway_payout_token`, at least 32
    bytes and distinct from every other credential. The name must ALWAYS be
    in the env file; leave the value EMPTY until the coordinator accepts the
    token (an empty value sends the service token on those routes). Rollout
    order: [coordinator internal listener runbook](../../docs/runbooks/coordinator-internal-listener.md);
  - `COORDINATOR_CLIENT_CERT_PEM` and `COORDINATOR_CLIENT_KEY_PEM`: the
    gateway's TLS client certificate and private key for the coordinator
    (mTLS on every buyer and operator URL request), each the standard
    base64 of the PEM on one line (`base64 < cert.pem | tr -d '\n'`);
  - `MACPROVIDER_KEY_HASH_SECRET`;
  - `MACPROVIDER_DEMO_SIGNING_SECRET`;
  - `MALIBU_ROUTER_API_KEY`;
  - `TEE_ROUTER_INBOUND_TOKEN`;
  - `TEE_ROUTER_UPSTREAM_API_KEY` (required and non-empty: `${NAME:?}`).
- **Endpoints and model:**
  - `GATEWAY_PUBLIC_BASE_URL`;
  - `COORDINATOR_BUYER_URL` and `COORDINATOR_OPERATOR_URL`, both
    `https://<coordinator-link-host>/…`;
  - `ROUTER_BACKEND_BASE_URL`;
  - `TEE_ROUTER_UPSTREAM_URL`;
  - `TEE_STAGING_MODEL_ID` and `TEE_STAGING_UPSTREAM_MODEL_ID`.
- **Optional, one-time database import** (`${NAME:-}`; all three or none,
  see [DB-IMPORT.md](DB-IMPORT.md)). The names must ALWAYS be in the env
  file, with EMPTY values on a normal deploy (`DB_IMPORT_URL=` and so on):
  the CLI builds `allowed_envs` from the env file's keys, and
  `verify_app_compose.py` requires all 20 names (these three and
  `COORDINATOR_PAYOUT_TOKEN` among them). After an import, blank the
  values; do not remove the names.
  - `DB_IMPORT_URL`;
  - `DB_IMPORT_KEY`;
  - `DB_IMPORT_SHA256`.

GitHub OAuth, wallet sessions, instant signup (config and kill switch) and demo
sessions (`kill_switch.demo_only`) are off. `features.instant_signup.enabled:
false` is a hard setting. The `kill_switch` values are only the **initial**
state: an operator change through `/admin/kill-switch` is persisted in
`gateway.db` and overrides the config at the next start. To-do: a config
setting for wallet sign-in (`/v1/auth/wallet/challenge` + `/verify`) in
`gateway/internal/config`.

## Relay video buyer reference (prod and standby)

The prod and standby gateways take two optional values (`${NAME:-}`,
SPEC-006-R033 item 13). Both names must ALWAYS be in every gateway env file
(each CVM's `.env.prod`, and any `.env.standby`; empty is allowed); `check_env_file.py` and
`verify_app_compose.py` require them. The TEE takes them from the env only:
config-init refuses `video_relay_base_urls` and `video_buyer_ref_secret` in
`ROUTER_BACKEND_MODELS_YAML_B64`.

- `MALIBU_RELAY_BASE_URLS`: comma-separated relay video bases, each the exact
  `base_url` of the video models served by a relay (for example
  `https://<relay-host>/_relay/video`), each listed once. Only an exact
  scheme, host and path match makes a model a relay target. The TEE rule is
  https only; the gateway itself also accepts http on a loopback host, for
  local runs.
- `MALIBU_RELAY_BUYER_REF_SECRET`: the buyer reference key. The TEE rule is
  64 hex characters (`openssl rand -hex 32`) or at least 43 base64url
  characters, with no whitespace, distinct from every other value. This is
  stricter on purpose than the gateway's own check (at least 32 bytes), so a
  typed password is refused at preflight. It never leaves the gateway.

**The same secret on both CVMs.** Both gateway CVMs MUST carry the same
`MALIBU_RELAY_BUYER_REF_SECRET`: with two values, one account gets two
references and twice its per-buyer allowance at the relay. The same goes for
`MALIBU_RELAY_BASE_URLS`. With both CVMs on `docker-compose.prod.yaml`, that
means the two `.env.prod` files. The TEE discards gateway logs, so
`gateway-roll.sh` checks it with `check_env_file.py --same-relay-ref`
(secrets compared by digest, relay bases after normalization; it fails if
they differ or if only some files set the secret):

- `--mode deploy-prod` and `--mode deploy-standby` need `--peer-env <the
  other CVM's env file>` whenever the env being deployed sets either value,
  and compare the two (plus `--standby-env` in `deploy-prod`, if given)
  before anything is deployed. `--peer-env` may not be the deployed file
  itself;
- every mode given two or more env files (`--standby-env`, `--prod-env`,
  `--former-primary-standby-env`, `--peer-env`) compares them: `preflight`,
  `roll`, `rollback` and `switch` included.

It prints only the secret's fingerprint (8 hex digits, not secret); record
it with the rollout. Every env file it reads, `--peer-env` included, must
stay within a strict syntax that the deploy tooling reads the same way:
`KEY=VALUE` lines (optionally `export KEY=VALUE`), comments and blank lines;
no `KEY: VALUE` lines, control characters (U+FEFF included), backticks,
multi-line quoted values, backslashes in quoted values or repeated keys.
The checker also reads each file with a port of the deploy tooling's own
reader (the dotenv parser of the phala CLI) and refuses the file when the
two disagree on any key or value, for example `K=v#c`, `K="v" # c` or a
`\n` in double quotes; write such values as plain `KEY=VALUE`. The
fingerprint and the comparison use the values the deploy tooling delivers. Rotate the secret in both files in one roll. Rotation gives every account a new
reference, which resets the relay's per-buyer history.

While either value is empty, no reference is sent and start frames to relay
models are refused (`503 video_start_frame_unavailable`); text-to-video keeps
working. Set `buyer_ref: true` on a relay video model in the models fragment
to make a missing value a startup error instead (`check_env_file.py` then
requires both values and that the model's `base_url` is listed). The
preflight reads the models fragment with PyYAML when it is installed (CI and
`requirements-check.txt` install it); without it, a flow-style entry such as
`{id: x, buyer_ref: true}` still needs both values, but its base is not
checked, so the gateway's own startup check is the backstop.

**Rollback** to a gateway without this feature, in this order:

1. Start from each CVM's current env file (its `.env.prod`, or
   `.env.standby` where one is used), not older copies, so model changes made
   since are kept.
2. In their models fragment, set `input_reference: false` on every
   relay-backed video model and drop any `buyer_ref` keys (an older gateway
   refuses unknown keys), so no start frame reaches a relay without the
   reference.
3. Remove the `MALIBU_RELAY_BASE_URLS` and `MALIBU_RELAY_BUYER_REF_SECRET`
   lines (an older compose file does not list them in `allowed_envs`), and
   confirm that the previous compose hash is still authorized.
4. Roll back (standby first, then the primary).

## Port policy and deploy

`phala.toml` declares `restrict_mode = true` with two ports:

- `8080` with `pp = true`: Caddy.
- `8090` without `pp`: the dstack guest agent, which serves attestation info.

The policy is stored in `app-compose.json`, so it is measured. Deploy from
`deploy/tee`:

```bash
python3 check_env_file.py docker-compose.prod.yaml <env-file>   # first: every required name set
phala deploy --pre-launch-script pre-launch.sh       # new CVM
phala deploy --pre-launch-script pre-launch.sh --cvm-id <vm-uuid>   # update
```

The CLI reads the env file named in `phala.toml` (`.env.staging`), encrypts
its values and takes `allowed_envs` from its keys. It must hold every name
under "Required environment", including the three `DB_IMPORT_*` names with
empty values on a normal deploy; a missing name changes `allowed_envs` and
`verify_app_compose.py` refuses the document.

`phala.toml` has no pre-launch key (phala CLI 1.3.1), so pass the flag every
time. You need a CLI with `phala port-policy`; older releases ignore the table
without a warning.

**After the first deploy: PROXY protocol `allow` range.**

1. Read the dstack gateway's source range as seen inside the CVM.
2. Add `allow <range>` to the `proxy_protocol` block of the Caddyfile template
   in `docker-compose.staging.yaml` (one place: the config-init env copy is
   the same YAML anchor), and replace the comment above `caddyfile`.
3. In `scripts/check_tee_compose.py`: add `"allow"` to `CADDY_DIRECTIVES` and
   `"allow": 1` to `CADDY_DIRECTIVE_COUNTS`, then replace the text of
   `CANONICAL_COMPOSE` with the output of `python3 scripts/check_tee_compose.py
   --print-expected canonical-compose`; add a mutation case in
   `scripts/tests/test_check_tee_compose.py`.
4. Update this section, merge, and redeploy (a new compose_hash, see "Known
   limits").

## Building, pinning and reproducing the images

### Image identity (content-derived)

Image bytes depend only on file contents, never on commit hashes or times, so
squash merges and rebases rebuild the same digests:

- **image-inputs-id** = sha256 of the exact output of
  `git --no-replace-objects ls-tree -r -z --full-tree <commit> -- <inputs>`, one NUL-terminated
  `<mode> blob <object id>\t<path>` record per file. Every entry must be a
  regular file (mode 100644 or 100755); symlinks and submodules are rejected.
  The inputs (`image_inputs.py`, `IMAGE_INPUTS`) are `gateway/`, `ehbp/`,
  `relayblind/`, `ss58/`, `.dockerignore`, both Dockerfiles,
  `build-images.sh`, `buildkit-image.txt`, `image_inputs.py` and
  `scripts/release/verify_binary_zdr.py`. Print it with
  `python3 deploy/tee/image_inputs.py id [--rev <commit>]`.
- **Build context = exactly the hashed blobs.** `build-images.sh` exports
  those blobs of the source commit (HEAD or `--source <commit>`; `pins` runs
  the source commit's own script, which exports its own HEAD) with `git cat-file` (`image_inputs.py
  export`) into `$OUT_DIR/context` and builds from there. Each blob is
  re-hashed against its object id and replace refs are ignored, so
  `.gitattributes` filters, line-ending conversion, `git replace`, ignored or
  untracked files and uncommitted edits never reach an image. Commit a change before building
  it; the script lists local changes it is ignoring.
- `VERSION` (gateway `-X main.version`) = image-inputs-id.
- `SOURCE_DATE_EPOCH` = `315532800` (1980-01-01T00:00:00Z), a constant.
- linux/amd64, `rewrite-timestamp=true`, no provenance or SBOM attestations,
  base images pinned by digest in the Dockerfiles, BuildKit pinned in
  `buildkit-image.txt` (the script creates a builder named after its digest).
- `Dockerfile.tee-router` uses exactly the env and `go build` flags of
  `gateway/scripts/build-tee-router.sh` (plus `GOTOOLCHAIN=local`);
  `scripts/tests/test_tee_image_inputs.py` enforces the parity.

### CI

- **Merge gate:** the `ci.yml` job `tee-images`, required by `ci-required`,
  first computes what changed since the merge base (`image_inputs.py changes`):
  - image inputs, `deploy/tee`, the checker or `security/confinement`
    changed: `build-images.sh build` of HEAD with `DETERMINISM=1` (both
    images, tee-router ZDR gate, `--no-cache` rebuild with identical digests);
  - the compose file changed (pins, pin state or anything measured):
    `build-images.sh pins --base <PR base | pushed main> --previous <rev>`:
    the pinned image-source-commit must be on main's first-parent chain; it
    is cloned and rebuilt with its own `build-images.sh` (and the Go version
    of its own `gateway/go.mod`), and both digests and the proof sha256 must
    equal the pins. A repin to an ancestor of the previously pinned source
    (a rollback) is printed as a WARNING in the job summary;
  - neither: it reports "pins not affected", skips the build and passes,
    so docs-only changes never depend on registries.
- **Publish:** `tee-images.yml` on `main` (environment `tee-images-publish`,
  deployment branch policy main only) runs `build-images.sh build` of HEAD
  with no registry credential, then `docker login`, then `build-images.sh
  push`: a push-by-digest rebuild that is a BuildKit cache hit of the gated
  build (the pushed digest must equal it), pull the tee-router back by digest,
  re-gate it, require a byte-identical binary, and only then tag
  `inputs-<image-inputs-id>` with `imagetools create --prefer-index=false`.
  Publishing is independent of the pins.

**Only digests are trusted.** The compose file pins images by digest, and
nothing security-relevant resolves an image by tag. The `inputs-<id>` tag is a
convenience label for people; the publish job never moves an existing tag.
The publish job's `GITHUB_TOKEN` (`packages: write`) exists for the whole job,
as for any job; no run step before `docker login` reads it, and the build
phase runs without a registry login.

The proof JSON and the buildx metadata are uploaded as a workflow artifact.
`TEE_ROUTER_BINARY_ZDR_PROOF_SHA256` hashes the proof JSON, which records its
`symbol_extractor` (`go-tool-nm` when Go is installed, else `nm`).

### Pinning

The pinned compose file records, for both Malibu images:

- `# image-source-commit: <40 hex>`: a `main` commit whose input blobs the
  pinned images were built from (the publish run of that commit printed the
  pin lines);
- `# image-inputs-id: <64 hex>`: the id of those inputs;
- the image digests and `TEE_ROUTER_BINARY_ZDR_PROOF_SHA256`.

Pins describe a build of their source commit, not of HEAD. A later commit on
`main` that changes an image input does not invalidate them: they still name
an older build that anyone can reproduce from the source commit. Any commit
whose inputs hash to the same id builds the same digests (squash-safe).
`image_inputs.py pin-source --compose deploy/tee/docker-compose.staging.yaml --base origin/main`
refuses pins whose source
commit is not on `main`'s **first-parent chain** (a PR-branch commit, a
commit only reachable through a merged side branch, or an unmerged commit is
unreviewed code) or whose inputs hash to a different id.

**The pinned build is reproduced with the source commit's own tooling.**
`pins` clones the source commit on its own (`git clone --shared`, so the
current checkout is untouched) and runs that commit's `build-images.sh build`
there, with its Dockerfiles, BuildKit pin, `image_inputs.py` and ZDR gate
script, all reviewed with it. The current checkout only orchestrates and
compares, so later changes to the build tooling on `main` do not break valid
pins. Requirement: the source commit's tooling must still run on today's
machines (bash, Docker, buildx, Go, the pinned base images on their
registries); if it no longer does, repin to a newer `main` commit.

While `x-malibu-pin-state: unpinned`, every pin field is the literal `<pin>`.
While `pinned`, every pin field is hex. `check_tee_compose.py --require-pinned`
checks presence and format only; that the pins equal what their source commit
builds is proven by `build-images.sh pins` (CI whenever the compose file
changes, and step 3 of "Verifying a deployment").

**First pin:**

1. Merge the unpinned deployment. `tee-images.yml` publishes the images of
   that `main` commit; its summary prints the pin lines (image-source-commit,
   image-inputs-id, both digests, the proof sha256).
2. **Make both GHCR packages public** (required): package settings of
   `malibu-core-gateway` and `malibu-core-tee-router` -> visibility public.
   The CVM pulls them without credentials. The publish run ends with an anonymous
   pull check and fails until both are public; re-run it and wait for green.
3. Open the pin PR: paste those lines into `docker-compose.staging.yaml` and
   set `x-malibu-pin-state: pinned`. The compose file changed, so the merge
   gate runs `pins`: it rebuilds the pinned source commit and must match.
   Merging it starts another publish run; wait for it to be green.
4. Before every deploy, from a clean checkout of the `origin/main` tip, run
   `python3 scripts/check_tee_compose.py --require-pinned` and
   `bash deploy/tee/build-images.sh check-public` (anonymous pull of the
   pinned digests, no credentials).
5. The compose_hash of this deploy must be authorized for the app (KMS /
   on-chain allowlist, see "Known limits") before the CVM can boot and
   receive keys; then deploy.

**Steady state:**

- *Gateway, tee-router or build changes* (anything in the image inputs,
  including `buildkit-image.txt`): merge normally. A BuildKit or base-image
  bump also updates this README's "Pinned inputs" in the same PR (the checker
  compares them). The merge gate builds
  HEAD; the pins are untouched and stay valid. To deploy the new images, wait
  for their publish run, then open a repin PR with its pin lines. The publish
  workflow keeps at most one pending run, so after several quick pushes to
  `main` the next publish run may be for a later commit; repin to that one.
  Only the publish run on `main` prints pasteable pin lines; CI builds of a
  pull request print "not pinnable".
- *Go version bumps*: both Dockerfiles pin the `golang` base image by digest
  with `GOTOOLCHAIN=local`. A PR that raises the `go` directive in
  `gateway/go.mod` also bumps both Dockerfile base images (and this README's
  "Pinned inputs", which the checker compares) in the same PR.
- *Compose-only changes* (Caddyfile, gateway config, hardening): the merge
  gate re-proves the existing pins by rebuilding their source commit. A new
  compose_hash needs authorization ("Known limits").
- *Prod file changes*: `docker-compose.prod.yaml` is pinned whole by
  `PROD_CANONICAL_SHA256` in `scripts/check_tee_compose.py`, over the parsed
  file with only these fields masked: the gateway and db-import digests and
  the tee-router image (equal to staging's), the tee-router environment
  (equal to staging's in plain mode, an exact set in attested mode), its
  memory limit (attested only), config-init's copies of the two templates
  (equal to the anchors), the pin state, and in attested mode the
  sealed-only lines of the gateway template. Quoted values must fit on one
  line, and the ZDR proof line must hold exactly the parsed value. Comments
  and YAML-equivalent spellings are not hashed. In attested mode the policy
  hash, the attested image digest, the proof and the overlay commit are
  checked for form, not pinned: a reviewer compares them with the private
  build and the policy. Any other change (a Caddyfile route, the config-init script, a new
  gateway secret, a mount) fails `tee-compose-check` until the same PR sets
  the new value from `python3 scripts/check_tee_compose.py --print-expected
  prod-hash`. A repin does not change it. A new gateway secret also goes into
  `.env.prod` and `allowed_envs`.
- *Seccomp profile changes*: `security/confinement/gateway-tee.seccomp.json`
  is embedded in `pre-launch.sh` and hashed into the compose file
  (`TEE_ROUTER_CONFINEMENT_HASH`), so the PR changes the compose file too and
  the pins are re-proven; the profile is not an image input. After editing
  the profile:

  ```bash
  # pre-launch-registry-login while the prod file is in attested-upstream mode, else pre-launch
  python3 scripts/check_tee_compose.py --print-expected pre-launch-registry-login > deploy/tee/pre-launch.sh
  python3 scripts/check_tee_compose.py --print-expected hash   # paste into the compose file and this README
  python3 scripts/check_tee_compose.py
  ```

Branch protection does not have to require up-to-date branches: a PR that
does not touch the compose file never re-checks pins, and one that does
rebuilds the pinned source commit, which other PRs cannot change.

### Reproducing the pinned images locally

Requirements: Docker with buildx (the script creates a `docker-container`
builder from the source commit's `buildkit-image.txt`), bash >= 4.4 (macOS
ships 3.2: use Homebrew `bash`), git with full history, Python 3.12 with
PyYAML, and on PATH the Go version of the **source commit's**
`gateway/go.mod` (`git show <source>:gateway/go.mod`). The proof JSON records
the symbol extractor (`go tool nm`, else `nm`) and the symbol count, so a
different Go toolchain or a missing Go changes the proof hash even though the
binary is identical; CI uses `actions/setup-go` with that `go.mod`. Network
access to the registries is needed.

Run it from the `origin/main` tip (trusted tooling); the deployed commit is
only read, never checked out:

```bash
git clone https://github.com/MalibuAI/malibu-core && cd malibu-core   # at the origin/main tip
python3 -m pip install --require-hashes --only-binary=pyyaml -r deploy/tee/requirements-check.txt
DETERMINISM=1 OUT_DIR=/tmp/tee-images bash deploy/tee/build-images.sh pins --base origin/main --compose-from <deployed commit>
bash deploy/tee/build-images.sh check-public --compose-from <deployed commit>
```

`--compose-from` reads the pins from the deployed commit's compose file (`git
show`). `pins` checks that the pinned image-source-commit is on
`origin/main`'s first-parent chain and that its inputs, under the source
commit's own input list, hash to the pinned image-inputs-id, clones the source commit, runs
its own `build-images.sh build` with `DETERMINISM=1` (checker, both images,
ZDR gate, `--no-cache` rebuild), and exits non-zero unless both digests and
the proof sha256 equal the pins. Exit 0 proves the pinned digests are the
gated images of that reviewed source.

## Verifying a deployment

All four steps are required; each proves one link of the chain.

1. **Fetch** `tcb_info.app_compose` from the guest agent on port 8090
   (`https://<app-id>-8090.<phala-gateway-domain>`, also shown by the Phala
   Trust Center), and save it byte for byte as `app_compose.json`.
2. **The deployment is reviewed, CI-green, pinned repo state.** From a clean
   clone at the `origin/main` tip (never a checkout of the deployed commit),
   with `gh` authenticated (read access to Actions):

   ```bash
   git fetch origin && git checkout --detach origin/main
   python3 -I -B deploy/tee/verify_app_compose.py app_compose.json                 # lists candidate commits
   python3 -I -B deploy/tee/verify_app_compose.py app_compose.json --commit <deployed commit>
   # prod CVM: check against docker-compose.prod.yaml / phala.prod.toml instead
   python3 -I -B deploy/tee/verify_app_compose.py app_compose.json --target prod --commit <deployed commit>
   ```

   `--target` (default `staging`) selects the compose file every step reads:
   its history (the pins-proof commit whose `ci-required` run must be green),
   its image pins, and the document comparison. With `--target prod` the
   verifier also requires the prod file's image pins to equal the staging
   file's at the deployed commit, the pins `build-images.sh` reproduces. For
   an attested prod file that covers the gateway only ("Attested upstream").

   `-I -B`: isolated mode (no script directory, user site or environment on
   the import path) and no bytecode. The verifier also refuses ignored Python
   files (`.pyc`, `__pycache__`) under the deployment paths and compiles the
   trusted `image_inputs.py` from its source.

   Trust order: the verifier, the pin check and the document rules come from
   this trusted checkout. It requires the checkout to be on `main`'s
   first-parent chain, clean and without assume-unchanged / skip-worktree
   entries, and `origin` to be `MalibuAI/malibu-core` (`--repo` for another
   repository); it prints the slug. The deployed commit is read only as git
   objects, and none of its files is used before it is proven reviewed. Its
   deployment paths are then exported from the raw blobs (`ls-tree` +
   `cat-file`, each re-hashed); every entry must be a regular file, and a
   commit whose `.gitattributes` sets `export-subst`, `ident`, `filter`, `eol`
   or `text` on them is refused.
   Without `--commit` it lists the `main` commits whose compose file and
   `pre-launch.sh` equal the document.

   Provenance: it fetches the base ref; the deployed commit is on `main`'s **first-parent** chain
   (it was itself merged, not merely reachable through a merged side branch;
   with squash-only merges every first-parent commit is one reviewed PR); a
   push-to-`main` run of `.github/workflows/ci.yml` for that commit has a
   successful `ci-required` job in its latest attempt (`gh api`;
   `--skip-ci-check` exists for offline use and prints a loud warning). If
   that run was cancelled because a newer push to `main` superseded it, re-run
   it (or just `ci-required`) on that commit in the Actions UI; the verifier
   accepts the successful re-run. The same holds for the commit that last
   changed the compose file (the CI run that proved the pins). Only then are
   the deployed commit's files exported to a temp dir, where its
   `check_tee_compose.py --require-pinned` must pass; and
   the pinned image-source-commit is on `main`'s first-parent chain and its
   inputs hash to the pinned id. It prints the deployed commit and the pinned
   source commit, each with how many commits `main` is ahead of it: **check
   that this is the intended release**, since an older reviewed compose file
   would pass every other check (silent rollback).

   Document: strict JSON (no duplicate keys, no raw CR); every key known and
   the keys this deployment sets present; `docker_compose_file` and
   `pre_launch_script` byte-equal to the repo files; `allowed_envs` exactly
   the compose file's `${NAME:?...}` names plus its `${NAME:-}` names, which
   may only be the three optional DB_IMPORT_* values and
   `COORDINATOR_PAYOUT_TOKEN` (the 20 under "Required environment"); `port_policy` equal to `phala.toml` with exact JSON types;
   `runner` `docker-compose`; `public_logs`/`public_sysinfo` false,
   `public_tcbinfo` and `secure_time` true; KMS key provider, no local key
   provider, instance ids on; `manifest_version` the number 2 or the string
   `"3"` (dstack 0.6.7); `storage_fs` `ext4` or `zfs`; `swap_size`,
   `snapshotter`, `event_log_version`, `storage_discard`, `features` and
   `requirements` limited to their safe values (`tdx_measure_acpi_tables`
   never false; no ephemeral disk, launch token, health file, platforms or GPU
   policy); `bash_script`, `init_script`, `docker_config` and
   `verity_volumes` absent or empty; `key_provider_id`, which identifies the
   KMS that releases the app keys (dstack 0.6.7: the KMS public key, hex SPKI
   DER), required and byte-equal to the reviewed value in the deployed
   commit's `deploy/tee/kms-key-provider-id.txt` (one line of lowercase hex;
   a missing or malformed file fails the check; absent, null or empty in the
   document fails too, since `kms_enabled` is pinned true), and printed. Only `name`,
   `salt`, `env_pubkey`, `version` and `default_gateway_domain` are free
   (exact type string) and printed. A KMS change is a reviewed PR to that
   file, like `phala.toml`; it is a verifier input, not an image input, so it
   does not change the image-inputs-id. Only then does it print
   `compose_hash`. The key list comes from the
   phala CLI 1.3.1 app-compose schema; tighten it to the exact keys of the
   first deployed `app_compose.json`.
3. **The pinned images are the gated images of their source, and public.**
   Run "Reproducing the pinned images locally" from the same `origin/main`
   tip with `--compose-from <deployed commit>`; it rebuilds the pinned
   image-source-commit with that commit's own tooling, so it stays valid
   while `main` moves on, and must exit 0, as must `check-public`. Without
   this step the pins are only what CI reported.
4. **The CVM runs that compose_hash.** The compose hash is reproducible only
   for the `compose-hash` event in RTMR3. The other RTMR3 events (app-id,
   instance-id, key provider) and MRTD / RTMR0-2 come from the platform and the
   dstack OS image, not from this repo. Check the TDX quote with DCAP; replay
   `tcb_info.event_log` into RTMR3 and confirm it equals the quoted RTMR3;
   confirm the `compose-hash` event equals the value from step 2; pin MRTD /
   RTMR0-3 with `macprovider-verify tee` (`expected_rtmr3`, …).
   `macprovider-verify tee` verifies the quote and pins RTMRs. With
   `--require-app-identity` it also replays the event log and pins the
   image registers, app-id and KMS key-provider id
   (`sdk/reference/APP-IDENTITY.md`); it does not compare or print the
   `compose-hash`, so the check against step 2 above stays manual. Run it with `--url` set to the public
   gateway: it reads `/.well-known/hpke-keys` and `/v1/ehbp/attestation`
   from that one URL (give the bare origin: the CLI appends the paths, so a
   query string in `--url` does not work), and the gateway passes both
   through, without client credentials, to the tee-router of the default
   EHBP model, so the CLI verifies that model and checks the bundle's
   `ohttp_keys_sha256` against the served keys. The gateway reuses a
   successful bundle for up to 5 seconds and rate-limits the route per IP.

Recommended repository setting: squash-only merges into `main`, so that the
first-parent chain is exactly the sequence of reviewed PRs.

## Publishing reference values

`sdk/reference/malibu-tee-reference.json` holds the values buyers pin with
`MALIBU_TEE_IMAGE_PINS` and `MALIBU_TEE_APP_IDENTITY` (rule:
`sdk/reference/APP-IDENTITY.md`). An ordinary release (a new `compose_hash`)
changes none of them. Update them when one of these changes:

- **dstack OS image** (MRTD, RTMR0-2), e.g. a Phala image upgrade;
- **app-id**: a new app, not an upgrade of the existing CVM;
- **KMS** (key-provider id): also changes `kms-key-provider-id.txt`.

Steps, before buyers depend on the new values:

1. Read the new values from a CVM already on the new image, app or KMS:
   `malibu verify --url <origin> --json` prints `measurements` and
   `eventLog.appId` / `eventLog.keyProviderId`. That is trust on first use:
   before committing new image values, check MRTD and RTMR0-2 against the
   measurements dstack / Phala publish for that OS image release (for example
   computed with `dstack-mr` from the published image), and the key-provider
   id against `kms-key-provider-id.txt` review.
2. In one PR, update the reference file, the SDK and verifier constants
   (`sdk/js/src/attestation.ts`, `sdk/python/src/malibu_sdk/attestation.py`,
   `verify/internal/tee`) and, for a KMS change, `kms-key-provider-id.txt`.
   The parity tests in each package fail until all of them agree.
3. Rebuild the shared corpus from a fresh capture of the new endpoint:
   `python3 sdk/reference/build_corpus.py <bundle.json> <hpke-keys> <now-ms>`
   (the public `/v1/ehbp/attestation` body and `/.well-known/hpke-keys`).
4. Update the reference values on malibu.tech/verify (MalibuAI/malibu,
   `verify/index.html` and `network/index.html`).
5. Release the SDKs and `malibu-verify`. Releases with the old values fail
   `--require-app-identity` / `MALIBU_TEE_APP_IDENTITY` against the new CVM,
   so announce the change with the release.

## Attested upstream (prod)

In attested-upstream mode (SPEC-054-R010), tee-router does not forward to an
unmeasured `TEE_ROUTER_UPSTREAM_URL`. It verifies the inference backend's own
TEE before every use and encrypts each request to the verified instance. The
backend adapter is not in this repository: it is compiled into a privately
built tee-router image. `docker-compose.prod.yaml` is in this mode; the staging
and standby files are not. The checkers accept it only for
`docker-compose.prod.yaml`, and only in full:

- **tee-router image:** `ghcr.io/malibuai/malibu-core-tee-router-attested@sha256:<digest>`,
  as the first lines of the tee-router service, directly below
  `# attested-core-commit: <40 hex>` and `# attested-overlay-commit: <40 hex>`.
  Each of these three strings appears exactly once in the file.
  - The core commit is the malibu-core commit the image was built from. It
    must equal the gateway's `image-source-commit`: both images come from one
    reviewed commit, so the gateway that enforces `tee_sealed_only` is the one
    deployed. `verify_app_compose.py` also requires that commit to contain
    `gateway/internal/attestedupstream`.
  - The overlay commit is the private adapter commit.
  - The package stays private. Parity with the staging file covers the
    gateway pins only.
  - `TEE_ROUTER_BINARY_ZDR_PROOF_SHA256` is the proof of the attested binary,
    from the private build. It must differ from the public tee-router's.
- **tee-router environment, exactly:**
  - the usual literals and hashes;
  - `TEE_ROUTER_UPSTREAM_POLICY_SHA256: "<64 hex>"` (quoted) and
    `TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM: "true"`, both literals and so
    measured;
  - `TEE_ROUTER_UPSTREAM_POLICY_B64`, `TEE_ROUTER_UPSTREAM_API_KEY` and
    `TEE_ROUTER_INBOUND_TOKEN`, as required references;
  - `GOMEMLIMIT`.

  There is no `TEE_ROUTER_UPSTREAM_URL`. tee-router refuses to start unless
  the delivered policy hashes to the literal. Like staging, the prod services
  may set only the allowed compose keys; tee-router never gets `command`,
  `entrypoint` or `env_file`. In both modes the rest of the prod file must
  match `PROD_CANONICAL_SHA256` (see "Prod file changes"); in attested mode
  the hash masks only the `ehbp: tee_sealed_only: true` lines of the gateway
  template. References name their own key, and double-quoted values carry no
  backslash escapes.
- **Memory:** `mem_limit` on tee-router, with `GOMEMLIMIT` at most 90 % of it.
- **Gateway:** `features.ehbp.tee_sealed_only: true` in the gateway template,
  so a `-tee` model is served only sealed. The checker refuses that flag
  without the attested tee-router.
- **Sealed route:** the models fragment is an unmeasured env value, so the
  measured config-init refuses one in which any `ehbp_upstream_url` is not
  `http://127.0.0.1:18443`, which uses YAML tags, anchors, aliases or
  backslash escapes, which loads a route snapshot, or which holds anything
  but printable ASCII and newlines (YAML also breaks lines at CR and Unicode
  line separators, which grep does not see) (both prod modes).
  `check_env_file.py` applies the same rules before the deploy. Sealed
  requests therefore reach only the tee-router in the same CVM.
- **Registry login:**
  - `pre-launch.sh` carries the registry-login block
    (`check_tee_compose.py --print-expected pre-launch-registry-login`) while
    the prod file is in this mode, and only then.
  - The block logs in to `ghcr.io` with the encrypted
    `DSTACK_DOCKER_REGISTRY`, `DSTACK_DOCKER_USERNAME` and
    `DSTACK_DOCKER_PASSWORD`, then unsets them. Use a token of a dedicated
    machine account that can read only this package: a classic token with
    `read:packages` reads every private package its account can see. `docker
    login` keeps the token in the CVM's Docker credential store, so revoke
    the old token at every rotation and after a rollback.
  - A failed login is only a warning: an image already on the CVM still
    starts, and a missing one fails at pull time.
  - `verify_app_compose.py --target prod` allows those three names in
    `allowed_envs` only with that block and an attested prod file. No compose
    service may reference them.
  - The token's lifetime bounds how long the CVM can pull: note its expiry,
    and rotate it in the encrypted env before then.
  - A failed pull stops the whole stack on that CVM, not only tee-router:
    the gateway depends on it. Before every deploy, log in with the env
    file's own values on the operator machine and pull the pinned digest, and
    deploy onto the standby first, so a bad token never takes down the
    primary.
- **Env check:** `check_env_file.py` (also run by `gateway-roll.sh`) requires
  the three registry values, compares the policy's sha256 with the literal,
  and refuses a leftover `TEE_ROUTER_UPSTREAM_URL`. It also refuses a sealed
  route (one with `ehbp_upstream_url`) whose model, `upstream_id` or else
  `id`, is not in the policy: tee-router would refuse it and, with
  `tee_sealed_only`, plaintext is refused too. In both prod modes it checks
  the models fragment as config-init does.

Measured: the policy hash, the image digest and both commits. Not measured:
the policy bytes, the backend credential and the registry token, which are
all encrypted env values. Whoever holds the policy bytes checks them against
the hash. The tee-router image is not publicly reproducible: anyone with read
access to the adapter repository can rebuild it with its `build.sh` and
compare the digest. For an attested prod file, "Verifying a deployment"
differs:
- prod's gateway pins, not its tee-router pins, equal staging's;
- `check-public` covers the gateway only.

CI checks the form of the image digest, the overlay commit, the ZDR proof and
the policy hash, not their values. Before such a PR is merged, someone with
read access to the adapter repository rebuilds the image from the two commits
and compares the digest and the proof, and compares the policy hash with the
policy.

Evidence that answers name (`GET /v1/ehbp/upstream-evidence/sha256:<digest>`)
is held in the memory of the tee-router that served them. After a role switch
or a tee-router restart it can no longer be fetched, although the answer was
valid. An answer that still runs on the former primary after a switch names
evidence that the new one does not have. Clients should fetch it as soon as the
first event names it.

Before the cutover:

1. Run the adapter's live check against the backend. If no instance passes
   the policy, every sealed request would fail with
   `upstream_attestation_failed`.
2. List the callers that send plaintext or use `/v1/responses` or
   `/v1/messages` with a `-tee` model, and move them. After the cutover:
   - a `-tee` model is served only sealed, and only on `/v1/chat/completions`;
   - other routes get 400 `enclave_cache_route_unsupported`;
   - plaintext gets 400 `ehbp_required`;
   - tee-router refuses models outside the policy (`model_not_allowed`). The
     gateway passes on neither that code nor `upstream_attestation_failed`:
     buyers see 400 `routed_backend_error` and 502
     `routed_backend_unavailable`.

   The rule covers every route whose id or alias ends in `-tee`, in any
   case, and every route with `ehbp_enabled` and an `ehbp_upstream_url`. A
   route's `upstream_id` does not count: a plain route to a backend model
   named `-TEE` stays a plain route. Decode
   the models fragment of both CVMs: each such route must be meant to be
   sealed-only, and its `upstream_id` must be in the policy. A route whose
   backend is not in the policy loses its `ehbp_upstream_url` in the same
   env change, and its catalog entry leaves `trust_tier = "tee"`.
3. Rehearse the cutover branch's prod compose on a throwaway CVM with
   neutralized env values. This first proves the registry login (dstack must
   pass the encrypted values to the pre-launch script), the private pull,
   the policy-hash match, the memory limits and the adapter under the
   seccomp profile. Use the real policy and a working backend credential, and
   require one sealed answer that says `upstream=gpu-tee-attested`.
   The dstack rootfs is read-only, so the login block keeps docker's config
   on tmpfs (`/tmp/.malibu-docker`), pulls the compose images with it, then
   logs out and removes it. The console must show `malibu pre-launch: pulled
   the compose images`; a `docker login` error is printed above the warning.
4. Pull the private image once with the read-only token.

Cutover, in one PR:
- build and push the private image from the gateway's pinned commit (which
  must have `gateway/internal/attestedupstream`);
- write the policy and its hash;
- switch the prod tee-router block and the gateway flag as above;
- regenerate `pre-launch.sh` with the login block.

Then deploy, one CVM at a time. In the env file of **each** CVM add
`TEE_ROUTER_UPSTREAM_POLICY_B64` and the three registry values, and remove
`TEE_ROUTER_UPSTREAM_URL`; keep the old files for the way back.
`check_env_file.py` checks only that the registry values are set: run
`docker login` and pull the private image with the values read from that
env file before deploying it.

1. `gateway-roll.sh --mode deploy-prod` onto the CVM that is the standby,
   with `--peer-env <the other CVM's .env.prod>` when the env sets a relay
   buyer reference value (see "Relay video buyer reference"). Wait until its
   replication status is verified again.
2. `--mode switch`, at a time when few long answers run (`running_answers` in
   the primary's status). The status says nothing about tee-router, and the
   standby has no public listener, so a tee-router that cannot start or cannot
   verify its backend shows only now.
3. Do not wait for that command to end. As soon as it prints that the public
   origin reaches the new primary, send one sealed request to a `-tee` model
   through the public origin from a second terminal, and check that the answer
   says `upstream=gpu-tee-attested` (`gateway-roll-probe.py` sends plaintext
   and cannot test this). If it fails, go back with another `--mode switch`:
   the other CVM still runs the old file. It must first be a verified standby
   again, which can take about an hour while long answers end there.
4. Let it run for a while before step 5. The way back to the old file by a
   switch ends there.
5. `--mode deploy-prod` onto the other CVM, which is the standby now (again
   with `--peer-env`, now the first CVM's `.env.prod`).
6. Once its status is verified, `--mode switch` to it as well and repeat the
   sealed request: it has its own env file, and a fault in it would otherwise
   show only at the next failover. If it fails, switch back to the CVM that
   passed.

Between steps 2 and 5 the two CVMs behave differently for a `-tee` model:
only the old one serves plaintext. `pre-launch.sh` is shared, so the
`compose_hash` of the staging file and of `docker-compose.standby.yaml`
changes too: authorize both, and redeploy staging, or its verification fails
until then.

Rollback is a new PR, not a toggle: the flag and the policy are measured.
The prepared rollback branch pins the gateway of its day, so rebase it and
re-authorize its `compose_hash` with every repin PR; otherwise it also
downgrades the gateway. Revert
the prod file and `pre-launch.sh` to the plain form, whose tee-router pins
must again equal staging's. Reverting `pre-launch.sh` changes the staging and
standby `compose_hash` again, so staging is authorized and redeployed too. Prepare the
rollback branch, and authorize its `compose_hash`, before the cutover: a
rollback goes through the full image CI, and sealed `-tee` requests fail
until it is live. Restore `TEE_ROUTER_UPSTREAM_URL` and drop the
policy and registry values from the encrypted env. Otherwise `compose up`
refuses the missing required reference, or `allowed_envs` no longer
verifies.

After the cutover:
- **Every gateway repin**, staging included, needs a new private tee-router
  image built from the new commit: the attested core commit must equal the
  gateway's source commit. Someone with access to the adapter repository
  rebuilds it (rebasing the overlay if tee-router changed), pushes it, and
  puts the new digest, overlay commit and ZDR proof into the prod block in the
  same PR. Such PRs always run the full CI: the pin-only fast path does not
  match the attested layout. An urgent gateway fix waits for that build too,
  so at least two people should be able to run it; the prepared rollback to
  the plain form is the way out when none of them can.
- **A backend measurement change** (a new TEE build on the backend) needs a
  new policy: a PR with the new `TEE_ROUTER_UPSTREAM_POLICY_SHA256` and a
  redeploy with the new `TEE_ROUTER_UPSTREAM_POLICY_B64`. Until then
  instances on the new build fail verification.

## Regional API hostname

The prod Caddyfile has a second TLS site, `sg.api.malibu.tech`, for buyers
who reach the CVM through a regional L4 SNI passthrough. It is live on every
CVM that runs the prod compose file; buyers opt in by using the hostname. TLS
still ends in this CVM: the regional proxy forwards the raw TCP stream to the
same `:443`, and Caddy gets the certificate with TLS-ALPN-01 like the main
site.

Every buyer behind that proxy reaches the gateway with the proxy's one
client IP, so the regional site forwards only an allowlist
(`PROD_REGIONAL_GATEWAY_PATHS` in `scripts/check_tee_compose.py`):
inference, EHBP/attestation, API-key reads, `/healthz` and `/privacy`. Every
other path answers 404 there, including `/auth/*`, `/account`, `/docs`,
`/admin/*`, sign-in, signup, demo, promos, checkout, seller and support
routes. A gateway route added later stays 404 on the regional site until it
is added to the allowlist, after checking that it keys no limit on the client
IP. The listener sets `strict_sni_host on`, so a request whose Host differs
from its TLS SNI gets 421 and cannot reach the main site's routes through a
regional session. config-init refuses a `TLS_DOMAIN` equal to the regional
hostname.

Caddy strips `X-Malibu-Ingress` on the main and ops sites
(`header_up -X-Malibu-Ingress`) and sets `X-Malibu-Ingress: regional` on the
regional site (`header_up X-Malibu-Ingress regional`). The gateway trusts that
header only from a configured trusted proxy peer (`proxy.trusted_cidrs`) and
only for the exact single value `regional`.

For trusted regional requests, the gateway separates buyers instead of sharing
one IP bucket:

- Authenticated regional requests to `/v1/ehbp/attestation` and
  `/v1/ehbp/upstream-evidence/*` bucket rate limits by verified API key ID
  in a dedicated limiter separate from main-site IP buckets. On
  `/v1/ehbp/attestation`, unverified, invalid, revoked or ambiguous bearer
  tokens fall back to the shared keyless regional bucket; on
  `/v1/ehbp/upstream-evidence/*`, missing, invalid or revoked tokens are
  rejected with `401`/`403` before rate limiting. Speculative regional key
  lookups use a bounded negative cache and concurrency limit so bogus tokens
  cannot saturate the database read pool. Authenticated `/v1/models` requests
  bypass the public-read limiter.
- Keyless regional `/v1/ehbp/attestation` and `/v1/models` requests use a
  dedicated higher bounded keyless regional budget (600 RPM, backed by the
  in-memory caches and isolated from main-site IP eviction) and still return
  `429` with an integer `Retry-After`.
- During a primary switch (`switch_hold.go`), authenticated regional requests
  (using `Authorization: Bearer`, or `X-Api-Key` on Anthropic message paths)
  bucket per-client held/forwarded/body caps by verified account ID (falling
  back to key ID), while keyless, seller, wallet-session and unauthenticated
  regional requests share a smaller bounded keyless regional cap (`64` held,
  `128` forwards, `32 MiB` bodies). Aggregate regional caps (`384` held, `768`
  forwards, `96 MiB` bodies) keep regional traffic below the global switch-hold
  buffers. `PeerForwardHandler` strips `X-Malibu-Ingress`, so forwarded
  discovery reads during a brief handoff fall back to the shared proxy IP cap.
- SDKs handle `429` on `/v1/ehbp/attestation` in a separate SDK release (keep
  the cached verified key and honor bounded `Retry-After`, with bounded retries
  on cold start).

The regional hostname stays non-default for sealed clients until the gateway
release carrying this change is deployed and verified live.

Before the gateway deploy that first serves the hostname:

- DNS for the hostname, including its `_dstack-app-address` TXT record, and
  the regional proxy are in place.
- The regional proxy forwards only SNI `sg.api.malibu.tech` and refuses any
  other SNI.
- Whoever controls the address the hostname resolves to can pass
  TLS-ALPN-01 for it. A CAA record limits issuance to the CA this CVM uses,
  and the hostname is watched in certificate transparency logs. (Pinning the
  ACME account in CAA would break renewal after a standby promotion: only
  `caddy/certificates` is replicated, not the ACME account.)

Until DNS points at the CVM, Caddy keeps retrying the regional certificate in
the background; the main site is not affected.

## Replicated primary, standby promotion and upgrades

Production (`docker-compose.prod.yaml`) and standby (`docker-compose.standby.yaml`)
share the same explicit Docker volume names (`malibu-tee-prod_gateway-data` and
`malibu-tee-prod_caddy-data-v2`) so a promoted standby reuses its replicated
databases and C1 TLS storage directly under the production compose file.

- **Non-root Caddy and C1 ownership:** Both prod and standby run Caddy as
  `65532:65532` with `XDG_DATA_HOME: /var/lib/malibu-caddy-data` seeded from
  `Dockerfile.gateway` (`0700` dirs, `0600` cert/key files). In prod, Caddy
  binds internal `https_port 8443` (with explicit `alt_tlsalpn_port 8443` in
  `issuer acme`) and `:8080` while Docker publishes `"443:8443"` and
  `"8080:8080"`, keeping external TLS-ALPN-01 and `phala.prod.toml` unchanged.
  `config-init` writes the `caddy-mtls` client cert/key with mode `0444` so
  non-root Caddy (its sole runtime consumer, mounted read-only) can read them
  without adding `CAP_CHOWN`. Note: on the first deploy of this compose to an
  existing single-CVM prod deployment, `malibu-tee-prod_caddy-data-v2` starts
  empty (replacing the old root-owned `malibu-tee-prod_caddy-data` volume), so
  Caddy issues a fresh ACME certificate once on boot (brief `:443` gap; counts
  toward Let's Encrypt rate limits), and `gateway` logs a one-time
  `new database identity` message as it initializes `.replica-source`.
- **Operator keys (prod and standby):** `.env.prod` and every `.env.standby`
  carry three more required secrets, each at least 32 bytes and all different
  from each other and from `COORDINATOR_OPERATOR_KEY` (mint each with
  `openssl rand -hex 32`; `check_env_file.py` checks length and distinctness,
  and the gateway refuses to start otherwise):
  - `GATEWAY_ADMIN_KEY` (`admin.operator_key`): the general `/admin/*` routes;
  - `GATEWAY_REPLICATION_KEY` (`admin.replication_key`): fence, unfence,
    demote-reset and standby promote, and `GET /admin/replication/status`;
  - `GATEWAY_ADMIN_READ_KEY` (`admin.read_key`): `GET` on the status and
    metrics routes (counts and aggregates), for monitoring.

  `COORDINATOR_OPERATOR_KEY` stays the credential the gateway presents to the
  coordinator. While the measured template says
  `admin.accept_legacy_operator_key: true`, the gateway also accepts it on its
  own operator routes; `gateway_admin_legacy_key_accepted_total` on `/metrics`
  counts such requests, and `gateway_admin_auth_failures_total` counts refused
  ones. Alert on the rate of the second counter, not on its value: a client
  with an old key, and the roll script when it is allowed a transition key,
  each add to it. Setting the flag to `false` is a template change (a new
  compose hash) and belongs in a later release, after the first counter has
  stayed flat.
  The rules are SPEC-006-R042. Add the three names to the env files before
  deploying a compose file that requires them: Compose refuses to start
  without them. A gateway image without the `admin` block ignores it: move
  the gateway image pin to an image built with the block before the roll,
  otherwise the three keys have no effect and only `COORDINATOR_OPERATOR_KEY`
  opens the operator routes.
- **Admin routes per origin (prod):** the public TLS origin forwards, under
  `/admin`, only `/admin/tickets`, `/admin/tickets/*` and `GET` on
  `/admin/replication/status`, `/admin/signup-metrics`,
  `/admin/signups/summary` and `/admin/seller/analytics` (the last takes the
  general admin key, the others the read key); any other `/admin/*` path
  answers `404` there.
  The instance origin (`:8080`) forwards `/healthz` and `/admin/*` and
  nothing else. Send every other admin call, and every admin call that
  changes state (kill switch, capacity, fence, unfence, demote-reset, seller
  administration, support administration), to the instance
  origin. A primary on this compose is fenced and unfenced on its instance
  origin only: use this version of `scripts/ops/gateway-roll.sh` with
  `--primary-instance-url`, or a direct request to that origin.
  `check_tee_compose.py` pins both route lists, and
  `check_tee_caddyfile.py` parses the rendered Caddyfiles with the pinned
  Caddy image (CI, and the roll script's preflight when docker is installed).
- **Rolling back across this change:** (a) the env names are measured, so a
  rollback to the previous compose needs the env files that matched it: keep
  the pre-change `.env.prod` and `.env.standby` until the rollback window has
  closed. (b) A rollback runs the previous version of the roll script, which
  sends fence and unfence to `--primary-url`. Against a primary that runs
  this compose, use the zero-SSH flags (`--primary-instance-url`,
  `--standby-url`, `--former-primary-standby-env`) or pass the instance
  origin as `--primary-url`. (c) The gateway image pin and the compose move
  together: see the image note under *Operator keys* above.
- **In-enclave peer key:** Both prod and standby derive the peer mTLS Ed25519
  seed from the dstack guest agent via the one-shot `peer-key-init` service
  into a `tmpfs` volume (`peer-key:/run/malibu-peer:ro`, pinned alive by
  `netns`). Env-supplied peer seeds are refused across all TEE checkers. After
  a full CVM reboot or simultaneous `netns` + `gateway` stop, re-run `docker
  compose up` to repopulate the `tmpfs` seed (`docker-compose` restart policies
  alone do not re-run one-shot `peer-key-init`).
- **Shared volume caveats:** Both compose files omit `external: true` so fresh
  CVMs create their volumes automatically. When switching a CVM between
  `malibu-tee-standby` and `malibu-tee-prod`, Docker Compose emits a harmless
  `com.docker.compose.project` mismatch warning and reuses the existing volumes.
  Never run `docker compose down -v` on either stack.
- **One compose for both roles (`MACPROVIDER_GATEWAY_REPLICATION_ROLE=auto`):**
  both CVMs run `docker-compose.prod.yaml` and hold the same kind of
  `.env.prod`, which now has `MACPROVIDER_GATEWAY_PEER_URL` (the *other* CVM's
  `:9444` peer origin). The databases on disk decide who is the primary. See
  SPEC-006 v0.9.180.
  - *Switch roles:* `gateway-roll.sh --mode switch --primary-url <public>
    --primary-instance-url <A :8080> --standby-url <B :8080>` with the key
    files. It deploys and restarts nothing by itself. The slow work (hashing,
    catching up) happens while A serves. From the fence on, A holds new requests
    and forwards them to B once B serves (SPEC-006 v0.9.182). They wait as long
    as the drain, at most `--drain-timeout` (45 s) plus 20 s
    and never more than 65 s; past that they get `503`. If the drain takes
    longer than its timeout, the script unfences A, which then serves the held
    requests itself. `hold` in A's status shows how many wait; the script
    prints it before the demote and before an unfence. Realtime sessions are
    not held, and one client can have at most 128 requests waiting.
    Answers that run on A go on there while B serves; their writes go to B
    (SPEC-006 v0.9.183). A resets once the last one ended, which can take up
    to an hour. The script prints how many are left and must not be stopped:
    if it was, run `--mode demote-primary` for A again. Until A follows there
    is no standby. If the public origin does not reach B within 30 s, the
    script stops before the demote: A still forwards to B then. Look at B's
    front door, and run `--mode demote-primary` once the public origin answers
    from B.
    If A's reset fails again and again, or is refused with
    `replication_journal_not_empty`, an effect in A's journal cannot be
    settled (`journal_quarantined`, `journal_pending` in its status; once a
    reset has begun these read 0 and only the log says it). Wait until
    `running_answers` and `hold.forwards` are 0 there, because a restart cuts
    them. Then restart A's gateway: it comes up as `held`, keeps everything
    and B goes on serving. Then follow *Held gateway* below with
    `--accept-pending-journal`, after you compared the journal with B. When
    the two sides run different versions of these writes, the fence waits for
    running answers instead and the script prints a warning. Requests
    are held only when both sides run v0.9.182 or later; with an older standby
    they get `503` at once.
  - *Deploy a release:* `--mode deploy-prod` onto the standby CVM, wait until
    its status is verified again, publish its release (below), `--mode
    switch`, then `--mode deploy-prod` onto the other CVM, which is the
    standby now. Never deploy onto the CVM that serves. Each `deploy-prod`
    takes `--peer-env <the other CVM's env file>` when relay buyer reference
    values are set.
  - *Enclave release manifest gate:* pinned Malibu apps stop chatting with
    an enclave whose `compose_hash` and confinement hash are not listed in
    the signed `https://malibu.tech/.well-known/malibu-enclave-releases.json`,
    that the signed deny list revokes, or whose app-id, KMS key provider or
    dstack image differ from `sdk/reference/malibu-tee-reference.json`.
    `--mode switch` measures the standby before anything is fenced: its
    dstack guest agent `/prpc/Worker.Info` (`compose_hash` =
    sha256 of `tcb_info.app_compose`, checked against the RTMR3 event log;
    confinement = the measured `TEE_ROUTER_CONFINEMENT_HASH`), which must
    carry the standby's instance id. With `--standby-url
    https://<instance-id>-8080.<domain>` both the guest agent URL
    (`<instance-id>-8090`) and the instance id are derived; otherwise give
    `--target-attestation-url` and `--standby-instance-id` (the guest agent
    must be the instance's `<instance-id>-8090` origin, not the shared
    `<app-id>-8090` one). It measures live; a saved
    `--target-attestation-file`, or another URL than the one derived from
    `--standby-url`, is refused for a switch. Only the exact malibu.tech
    manifest URL is accepted (a loopback one only with throwaway test keys). It refuses unless
    all of the above hold; a fetch or signature failure also refuses.
    `--mode deploy-prod` needs `--standby-url` (it must answer as the
    standby) and the standby's instance id, checks with `phala cvms get
    --json` that `--prod-cvm-id` is that instance, and afterwards reports
    whether a switch to it will pass.
    `--mode roll` and `rollback` put a compose live that cannot be measured
    first and need `--allow-unlisted-compose-hash`; a zero-SSH roll
    (`--standby-url`) reports afterwards whether apps accept the promoted
    CVM. To go back without the bypass, `--mode deploy-prod` the older commit
    onto the standby (from a checkout of that commit; older tooling may lack
    the standby checks, so confirm the target by hand), then run `--mode
    manifest-check` (an earlier release stays listed as `previous`) and
    `--mode switch` from current main. Never revert the manifest file itself: apps keep the
    highest version they saw and refuse an older one, so a fix always rolls
    forward with a new version.
  - *Publishing a release:* after `--mode deploy-prod` onto the standby, run
    `--mode manifest-publish --standby-url <standby :8080> --to-ref <deployed
    commit> --malibu-repo <malibu checkout> --release-key-file <key-path>`
    (mode 600) from a clean checkout of that commit on `origin/main`. It
    checks the measured `app_compose` with `verify_app_compose.py --target
    prod --commit <deployed commit>`, signs manifest v(N+1) with
    MalibuAI/malibu's `scripts/sign-enclave-releases.mjs --add-release` in a
    temporary worktree (that script must match the sha256 pinned in
    `scripts/ops/enclave_release_gate.mjs`; bump the pin in a reviewed PR
    when it changes), opens a PR there and waits (default 30 min) until the
    site serves it. Merge that PR (the script never merges it), then
    `--mode switch`. `--allow-unlisted-compose-hash` is for emergencies only
    and prints a warning; on a switch it still refuses a revoked hash, an
    unverifiable deny list, a missing measurement or a different app
    identity. The gate needs Node.js (`scripts/ops/enclave_release_gate.mjs`,
    no packages; tests: `scripts/tests/test_enclave_release_gate.py`).
  - *First move to this compose:* an older primary has no automatic role, so
    this one deploy still uses the sequence below. The standby compose stays
    for it and for going back to an older image.
  - *Held gateway:* after a crash in the middle of a switch a gateway may
    refuse to serve (`role: held`). It stays so until an operator decides.
    Read `reason` and `peer` in its status. If the peer serves and took over
    (`peer.newer: true`), run `--mode demote-primary` against the held one
    (with `--accept-pending-journal` when it names unsettled journal effects).
    While `answers_pending` is `true` it is still bringing what its running
    answers left to the peer, and a demote is refused; wait for `false` first.
    `answers_pending_reason` says what it waits for. If that cannot come (the
    peer runs a version with other store calls), compare the journal with the
    peer, then demote with `--accept-pending-journal`: the
    unsettled effects stay in the journal directory, and the reservations of
    those answers stay on the peer until they expire.
    After a failover without a final sync, `newer` is no proof, because every
    start of a primary raises its generation: compare both gateways and keep a
    copy first.
    If the peer serves an older generation, the demotion is refused: the held
    databases may have the newest writes. Compare both gateways first, keep a
    copy (`-export-db`), and only then add `--force`. If
    the switch was given up and the peer is a standby, run `--mode unfence`.
    When the peer does not answer as a standby, or served in the meantime
    (`reason: conflict`: its writes are not in the held databases), unfence is
    refused: check that the peer was
    not promoted, then add `--force`. Never remove the
    `.handover` file of a gateway that keeps its databases.
  - *Image pin:* the pinned gateway image must know the automatic role
    (SPEC-006 v0.9.180 or later); an older one refuses to start with this
    compose. Update the pin before the first deploy of it.
  - *Going back to an image before SPEC-006 v0.9.183:* finish a running switch
    first (the former primary reports `role: standby`), deploy the older image
    onto the standby and switch to it; the fence of that switch waits for the
    running answers. An older version
    does not release reservations that a crash of the newer one left: their
    concurrency slots free up when they expire, and their tokens count against
    that day's quota.
- **Standby promotion sequence (planned handoff between the two composes):**
  1. Fence and drain the primary via `POST /admin/replication/fence` on its
     instance origin (`:8080`, replication key). It first
     hashes every database in full (at most 120 s, still serving); `409`
     `replication_fence_prepare_failed` means it is not fenced: retry, or send
     `skip_full_hash: true` when the hash cannot finish. Then wait
     until `GET /admin/replication/status` reports `drained: true` and all four
     settlement-journal counters (`journal_pending`, `journal_quarantined`,
     `journal_malformed`, `journal_torn_tails`) equal `0`.
  2. Stop the standby `gateway` container cleanly so its periodic sync loop
     cannot race `-sync-final` or `-promote` for copy/cert locks (never use
     `phala cvms stop`, which powers off the VM without container drain).
     Keep `netns` running so the `peer-key` `tmpfs` seed stays populated.
  3. Run a final verified sync pass as a one-shot container under the standby
     compose config and env (the image entrypoint is
     `/usr/local/bin/malibu-gateway`, not `gateway`):
     `docker compose -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -sync-final`
     (requires `MACPROVIDER_GATEWAY_REPLICATION_ROLE=standby`,
     `MACPROVIDER_GATEWAY_PEER_URL`, `MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE`,
     and `MACPROVIDER_GATEWAY_CADDY_DATA_DIR=/var/lib/malibu-caddy-data`).
  4. Verify and promote the standby copies under the same standby compose
     context (so `MACPROVIDER_GATEWAY_REPLICATION_ROLE` is not `primary` and
     `MACPROVIDER_GATEWAY_CADDY_DATA_DIR=/var/lib/malibu-caddy-data` is set so
     `RecoverCertsSwap` / `CheckCertsSwapClean` run):
     `docker compose -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -promote-dry-run`
     followed by `-promote` (with `-promote-min-generation` as needed).
  5. Deploy `docker-compose.prod.yaml` (with `phala.prod.toml` and `.env.prod`)
     onto the promoted CVM. Compared to `.env.standby`, `.env.prod` adds
     `CAPACITY_MONTHLY_BUDGET_USD`, `CAPACITY_TIER1_PERCENT`,
     `GATEWAY_CONCURRENCY_EXEMPT_IDS`, `TEE_ROUTER_UPSTREAM_API_KEY`,
     `TEE_ROUTER_UPSTREAM_POLICY_B64`, the three `DSTACK_DOCKER_*` registry
     values, `TLS_DOMAIN`, `UPSTREAM_ORIGIN_URL`, and the
     three **empty** `DB_IMPORT_URL=`, `DB_IMPORT_KEY=`, `DB_IMPORT_SHA256=`
     entries (required for `allowed_envs` and so `db-import` leaves the
     promoted DB untouched); it has no `TEE_ROUTER_UPSTREAM_URL`.
     `MACPROVIDER_GATEWAY_PEER_URL` must name the
     other CVM.
     Verify `/healthz` and `:443` TLS externally, and verify `/readyz`
     internally on `172.30.250.3:9443/readyz` (Caddy does not expose `/readyz`
     externally).
  6. Only after the promoted CVM is healthy and serving traffic, transition the
     former primary back to standby: remove its old `<db>`, `<db>-wal`,
     `<db>-shm`, `<db>-journal`, `<db>.replica-source` and
     `<db>.handover` files (or recreate
     its volumes cleanly) before starting `docker-compose.standby.yaml` so it
     reseeds over peer mTLS instead of refusing with `ErrNotReplica`.
     Note: `caddy/acme/` (ACME account key) is not replicated and is recreated
     on the promoted primary's next renewal.
- **Upgrading a replicated primary:**
  - *Rollback-safe releases (no one-way schema migration):* update the standby
    image first (a standby never opens or migrates SQLite until promoted),
    confirm replication parity and lag, follow the promotion sequence above to
    cut over to the standby, then clear the former primary's DB/marker files
    and bring it back up as standby on the new image.
  - *One-way schema migrations (where an older binary cannot reopen the
    migrated database):* take a pre-upgrade encrypted database backup
    (`-export-db`, see [DB-IMPORT.md](DB-IMPORT.md)), run the upgrade inside a
    planned maintenance window, do not rely on old-image failback, and restore
    the pre-upgrade backup if rollback is required.
- **Rolling deploy tooling:**
  - `scripts/ops/gateway_schema_check.py --from <ref> --to <ref> --json`
    classifies changes across both `gateway.db` (`maxKnownSchemaVersion`) and
    `seller-market.db` (`storeMigrations`) and emits `schema_rollback_safe`.
  - `scripts/ops/gateway-roll.sh` enforces `check_tee_compose.py
    --require-pinned`, `check_env_file.py`, `schema_rollback_safe` (hard
    refusal on `--mode rollback`), stages deploys in a private temp directory
    (never inside `deploy/tee`, never `--confirm-data-wipe`), checks all four
    settlement-journal counters during fence, supports zero-SSH HTTP rolls via
    `--primary-instance-url`, `--standby-url`, and
    `--former-primary-standby-env` (promoting the standby over `:8080`,
    verifying the new primary directly before demoting the former primary via
    `POST /admin/replication/demote-reset`, and checking 5 fresh connections on
    `--primary-url`), supports remote watchdog marker placement via
    `--roll-marker-ssh`, keeps legacy `--standby-exec-cmd` fallback with
    `--env-file .env.standby`, and unconditionally refuses `cvms stop`.
    It sends the replication key on control calls (`--replication-key-file`
    or `GATEWAY_REPLICATION_KEY`) and the monitor key on status reads
    (`--monitor-key-file` or `GATEWAY_ADMIN_READ_KEY`; the replication key
    when no monitor key is given), with per-target forms
    (`--primary-…-key-file`, `--standby-…-key-file`) that take precedence for
    their target. Every key source is checked once at startup (a scoped key
    holds at least 32 bytes) and a bad one stops the script before any
    request. A call carries only the key of its own class for its own
    target. For the roll that brings the scoped keys to instances which
    still take one key on every route, give that key per target
    (`--primary-operator-key-file`, `--standby-operator-key-file`) together
    with `--allow-transition-key`: the script then repeats a call that
    answered `401` with that target's key and prints one line naming the key
    class; each such repeat adds one to `gateway_admin_auth_failures_total`
    on that instance. Drop the three options after that roll. The
    `GATEWAY_OPERATOR_KEY` environment variable and `--operator-key-file`
    are not read. Before the fence, a roll reads replication status on the
    standby and on the primary's instance origin with the replication key
    and stops, with nothing fenced, unless both answer `200`. Fence, unfence
    and demote-reset go to `--primary-instance-url` only; the script stops
    before any change when only `--primary-url` is given for them.
    `--primary-url` is used for `GET /healthz` and
    `GET /admin/replication/status`.
  - With the automatic role a CVM with an empty data volume starts as a
    standby. Nothing is written to the volume before a primary answers, so it
    can still be seeded via `db-import`.
    `MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB=true` keeps a primary from ever
    creating an empty database.
  - `scripts/ops/gateway-roll-probe.py` probes `/healthz`, optional
    non-streaming completions (sending and recording UUID `X-Request-ID` for
    post-roll reconciliation), and optional SSE streams ending with
    `data: [DONE]`. Give it the public origin: the instance origin serves
    `/healthz` and `/admin/*` only (there, pass `--no-models` and no model).

## Known limits

Upgrades, rollback and data:

- **A new compose_hash needs authorization.** Any change to the compose file,
  `pre-launch.sh` or the port policy is a new `compose_hash`, which must be
  authorized for the app (KMS / on-chain allowlist) before it can boot or
  receive keys.
- **The data is tied to the app.** The `gateway-data` volume is encrypted
  with keys derived for this app-id. A new app (new app-id) cannot read it.
- **Back up and roll back with care.** Back up `gateway.db` before an
  upgrade. A newer gateway migrates the schema
  on boot, so rolling back to an older image after a migration may be
  impossible without restoring that backup.
- **Deleting the CVM loses unsettled data.** It destroys the volume, including
  any unsettled settlement journal. Drain and reconcile first
  (`/admin/settlement/reconcile`).

First-deploy checklist:

- **dstack socket:** tee-router (uid 65532) obtains a TDX quote through
  `/var/run/dstack.sock`.
- **Caddy as uid 65532** with `cap_add: NET_BIND_SERVICE` starts and listens
  on :8080 (the capability lets `exec` of the file-capability binary succeed;
  no-new-privileges applies).
- **config-init** renders both configs with busybox `grep -E` (the renderer
  is tested locally under `sh` and `dash`).
- **tee-router** serves requests under `gateway-tee.seccomp.json`.
