#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage: scripts/ops/deploy-pearl-coordinator.sh --tag vX.Y.Z --expected-commit SHA [options]

Deploy a verified signed Pearl runtime coordinator release (`coordinator`,
`coordinator-cli`, and changed `stats-*` sidecars) to a coordinator-only host
(where buyer gateway runs externally on Phala TEE). When `--db-backup auto` is
used, database backup is skipped for unchanged/additive schemas and fails closed
requiring explicit `--db-backup offline-copy` (WAL-checkpointed `cp`, never
live online `sqlite3 .backup`) for non-additive or unknown schemas.

Before anything is stopped, the new binary runs `--validate-boot` against the
live config, overlay and autotune feeds (binaries without that flag fall back
to `--validate-config` with a warning), and the service user must be able to
read the configured trusted-pool manifest witness and write to its directory
(skipped when the binary reports trusted pools as off). These checks run under
the live unit's filesystem restrictions.

A run whose release is already live is a no-op that exits 0 without stopping,
backing up or replacing anything. "Already live" (scripts/ops/coordinator_live_state.py)
means: /healthz on both ports reports the target version; the installed
coordinator, coordinator-cli and stats sidecars are root-owned regular files
hashing to the release's SHA-256s; the coordinator unit is active and its
running executable is that coordinator binary and serves both ports; the
coordinator-only release record names this release; and the release adds no
billing.routed_rate_card rows. It is checked while inspecting the host (only
when neither deploy lock is held) and again after the remote rollout holds
both locks, so a run that reaches the lock after an earlier run of the same
release finished exits 0 (a concurrent run still fails at the lock). A
config- or overlay-only change is not a release change: pass --force-redeploy
to reinstall and restart anyway.
The offline copy is taken under a SQLite write lock and hashed; a rollback
restores only the databases that changed since their backup, verifying each
against that hash, and stops waiting as soon as systemd restarts a
crash-looping coordinator.

Options:
  --tag TAG                       Release tag, vX.Y.Z (required)
  --expected-commit SHA           40-hex commit SHA expected in pearl-release.json (required)
  --host TARGET                   SSH host target (default: $PEARL_SSH)
  --repository OWNER/REPO         GitHub repo (default: MalibuAI/malibu-core)
  --db-backup MODE                auto | skip-additive | offline-copy (default: auto)
  --release-dir DIR               Use already-downloaded release directory
  --health-timeout SECONDS        Loopback /healthz wait timeout, 10..600 (default: 90)
  --dry-run                       Verify release, host posture, and schema diff without mutating host
  --allow-config-only-check       Deploy a binary that predates --validate-boot (for example an
                                  older tag as a rollback) with only --validate-config; the live
                                  autotune feeds are then NOT checked before the stop
  --force-redeploy                Reinstall and restart even when the target release is already
                                  installed and running (by default such a run is a no-op)
  -h, --help                      Show help
EOF
}

die() {
  printf '[deploy-pearl-coordinator] ERROR: %s\n' "$*" >&2
  exit 1
}

require_value() {
  if [[ "$1" -lt 2 ]]; then
    usage
    die "$2 requires a value"
  fi
}

tag=""
expected_commit=""
host="${PEARL_SSH:-}"
repository="MalibuAI/malibu-core"
db_backup="auto"
release_dir=""
health_timeout="90"
dry_run=false
allow_config_only_check=0
force_redeploy=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --tag)
      require_value "$#" "$1"
      tag="$2"
      shift 2
      ;;
    --expected-commit)
      require_value "$#" "$1"
      expected_commit="$2"
      shift 2
      ;;
    --host)
      require_value "$#" "$1"
      host="$2"
      shift 2
      ;;
    --repository)
      require_value "$#" "$1"
      repository="$2"
      shift 2
      ;;
    --db-backup)
      require_value "$#" "$1"
      db_backup="$2"
      shift 2
      ;;
    --release-dir)
      require_value "$#" "$1"
      release_dir="$2"
      shift 2
      ;;
    --health-timeout)
      require_value "$#" "$1"
      health_timeout="$2"
      shift 2
      ;;
    --dry-run)
      dry_run=true
      shift
      ;;
    --allow-config-only-check)
      allow_config_only_check=1
      shift
      ;;
    --force-redeploy)
      force_redeploy=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      usage
      die "unknown argument: $1"
      ;;
  esac
done

[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || {
  usage
  die "--tag must be vX.Y.Z"
}
[[ "$expected_commit" =~ ^[0-9a-f]{40}$ ]] || {
  usage
  die "--expected-commit must be a 40-char lowercase hex commit SHA"
}
[[ "$host" =~ ^[A-Za-z0-9][A-Za-z0-9._@-]*$ ]] || {
  usage
  die "--host (or PEARL_SSH) must match ^[A-Za-z0-9][A-Za-z0-9._@-]*$"
}
[[ "$repository" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || die "invalid --repository"
case "$db_backup" in
  auto|skip-additive|offline-copy) ;;
  *) die "--db-backup must be auto, skip-additive, or offline-copy" ;;
esac
if [[ ! "$health_timeout" =~ ^[0-9]+$ ]] || [ "$health_timeout" -lt 10 ] || [ "$health_timeout" -gt 600 ]; then
  die "--health-timeout must be an integer between 10 and 600"
fi
if [[ -n "$release_dir" ]]; then
  [[ -d "$release_dir" && ! -L "$release_dir" ]] || die "--release-dir must be an existing non-symlink directory"
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "$script_dir/../.." && pwd -P)"
pub_key="$repo_root/ops/station-updater/release-signing-public.pem"
[[ -f "$pub_key" && ! -L "$pub_key" ]] || die "release signing public key missing: $pub_key"

command -v openssl >/dev/null 2>&1 || die "openssl CLI is required locally"
command -v python3 >/dev/null 2>&1 || die "python3 is required locally"
command -v ssh >/dev/null 2>&1 || die "ssh is required locally"
command -v scp >/dev/null 2>&1 || die "scp is required locally"

sync_rate_card_helper="$script_dir/sync_routed_rate_card.py"
[[ -f "$sync_rate_card_helper" && ! -L "$sync_rate_card_helper" ]] || die "missing helper: $sync_rate_card_helper"
live_state_helper="$script_dir/coordinator_live_state.py"
[[ -f "$live_state_helper" && ! -L "$live_state_helper" ]] || die "missing helper: $live_state_helper"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/pearl-coord-deploy.XXXXXX")"
chmod 700 "$workdir"
remote_stage=""
cleanup_all() {
  rm -rf "$workdir"
  if [[ -n "${remote_stage:-}" ]]; then
    ssh "$host" 'bash -s --' "$remote_stage" >/dev/null 2>&1 <<'EOF' || true
rm -rf -- "$1"
EOF
  fi
}
trap cleanup_all EXIT

rel_dir="$workdir/release"
mkdir -p "$rel_dir"
chmod 700 "$rel_dir"

known_assets=(
  pearl-release.json
  pearl-release.json.sig
  checksums.txt
  checksums.txt.sig
  release-provenance.json
  coordinator-linux-amd64
  coordinator-cli-linux-amd64
  gateway-linux-amd64
  stats-inventory-sync-linux-amd64
  stats-billing-mirror-linux-amd64
  stats-hardware-verifier-linux-amd64
)

if [[ -n "$release_dir" ]]; then
  # Snapshot into private workdir to eliminate TOCTOU on shared --release-dir.
  for name in "${known_assets[@]}"; do
    src="$release_dir/$name"
    if [[ -L "$src" ]]; then
      die "refusing symlink in --release-dir: $src"
    fi
    if [[ -e "$src" ]]; then
      [[ -f "$src" ]] || die "expected regular file in --release-dir: $src"
      cp -p "$src" "$rel_dir/$name"
    fi
  done
else
  command -v gh >/dev/null 2>&1 || die "gh CLI is required unless --release-dir is supplied"
  gh release view "$tag" \
    --repo "$repository" \
    --json tagName,isDraft,isPrerelease,assets >"$workdir/gh-release.json" ||
    die "failed to inspect GitHub release $tag on $repository"

  download_patterns="$(python3 - "$workdir/gh-release.json" "$tag" <<'PY'
import json
import sys

doc = json.load(open(sys.argv[1], encoding="utf-8"))
expected_tag = sys.argv[2]
if doc.get("tagName") != expected_tag:
    raise SystemExit(f"release tag mismatch: {doc.get('tagName')!r} != {expected_tag!r}")
if doc.get("isDraft") is not False:
    raise SystemExit(f"refusing draft release {expected_tag}")
if doc.get("isPrerelease") is not True:
    raise SystemExit(f"refusing non-prerelease {expected_tag} for runtime lane")

asset_names = {
    row.get("name")
    for row in doc.get("assets", [])
    if isinstance(row, dict) and isinstance(row.get("name"), str)
}
required = [
    "pearl-release.json",
    "pearl-release.json.sig",
    "checksums.txt",
    "checksums.txt.sig",
    "coordinator-linux-amd64",
    "coordinator-cli-linux-amd64",
    "gateway-linux-amd64",
]
optional = [
    "release-provenance.json",
    "stats-inventory-sync-linux-amd64",
    "stats-billing-mirror-linux-amd64",
    "stats-hardware-verifier-linux-amd64",
]
missing = [name for name in required if name not in asset_names]
if missing:
    raise SystemExit("release missing required asset(s): " + ", ".join(missing))
for name in required + [o for o in optional if o in asset_names]:
    print(name)
PY
)"
  dl_args=()
  while IFS= read -r pattern; do
    [[ -n "$pattern" ]] && dl_args+=(--pattern "$pattern")
  done <<<"$download_patterns"

  printf '[deploy-pearl-coordinator] Downloading signed release %s from %s...\n' "$tag" "$repository" >&2
  gh release download "$tag" --repo "$repository" --dir "$rel_dir" "${dl_args[@]}"
fi

for name in "${known_assets[@]}"; do
  if [[ -L "$rel_dir/$name" ]]; then
    die "unexpected symlink in release snapshot: $rel_dir/$name"
  fi
done

printf '[deploy-pearl-coordinator] Verifying release signatures and checksums...\n' >&2
(
  cd "$repo_root"
  bash "$repo_root/scripts/verify-station-runtime-release.sh" \
    --tag "$tag" \
    --expected-commit "$expected_commit" \
    --repository "$repository" \
    --release-dir "$rel_dir" >&2
)

openssl dgst -sha256 -verify "$pub_key" \
  -signature "$rel_dir/pearl-release.json.sig" \
  "$rel_dir/pearl-release.json" >/dev/null ||
  die "pearl-release.json signature verification failed"

openssl dgst -sha256 -verify "$pub_key" \
  -signature "$rel_dir/checksums.txt.sig" \
  "$rel_dir/checksums.txt" >/dev/null ||
  die "checksums.txt signature verification failed"

verified_meta="$workdir/verified-release.json"
python3 - "$rel_dir" "$tag" "$expected_commit" "$repository" "$verified_meta" <<'PY'
import hashlib
import json
import pathlib
import re
import sys

rel_dir = pathlib.Path(sys.argv[1])
tag, commit, repo, out_path = sys.argv[2:6]
meta = json.loads((rel_dir / "pearl-release.json").read_text(encoding="utf-8"))
if meta.get("tag") != tag or meta.get("commit") != commit or meta.get("repository") != repo:
    raise SystemExit("pearl-release.json identity mismatch")

checksums = {}
for line in (rel_dir / "checksums.txt").read_text(encoding="utf-8").splitlines():
    parts = line.strip().split()
    if len(parts) == 2:
        checksums[parts[1].removeprefix("*")] = parts[0]

def verify_asset(asset_name: str, expected_sha: str) -> str:
    path = rel_dir / asset_name
    if path.is_symlink() or not path.is_file():
        raise SystemExit(f"missing regular asset file: {asset_name}")
    actual = hashlib.sha256(path.read_bytes()).hexdigest()
    if actual != expected_sha:
        raise SystemExit(f"{asset_name} digest mismatch against pearl-release.json")
    if checksums.get(asset_name) != actual:
        raise SystemExit(f"{asset_name} digest mismatch against checksums.txt")
    return actual

coord = meta["components"]["coordinator"]
op_artifacts = meta["operator_artifacts"]
cli = op_artifacts["coordinator_cli"]

coord_sha = verify_asset("coordinator-linux-amd64", coord["sha256"])
cli_sha = verify_asset("coordinator-cli-linux-amd64", cli["sha256"])

prov_path = rel_dir / "release-provenance.json"
if prov_path.is_file():
    prov_sha = hashlib.sha256(prov_path.read_bytes()).hexdigest()
    if checksums.get("release-provenance.json") != prov_sha:
        raise SystemExit("release-provenance.json digest mismatch against checksums.txt")

sidecar_map = {
    "stats_inventory_sync": "stats-inventory-sync",
    "stats_billing_mirror": "stats-billing-mirror",
    "stats_hardware_verifier": "stats-hardware-verifier",
}
sidecars = []
for key, install_name in sorted(sidecar_map.items()):
    if key in op_artifacts:
        entry = op_artifacts[key]
        asset_name = entry["asset"]
        sha = verify_asset(asset_name, entry["sha256"])
        sidecars.append({"asset": asset_name, "install_name": install_name, "sha256": sha})

embedded = coord.get("embedded_version") or tag
if not isinstance(embedded, str) or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", embedded):
    raise SystemExit(f"invalid embedded_version: {embedded!r}")

pathlib.Path(out_path).write_text(json.dumps({
    "coordinator_sha256": coord_sha,
    "coordinator_cli_sha256": cli_sha,
    "expected_embedded_version": embedded,
    "sidecars": sidecars,
}, indent=2, sort_keys=True), encoding="utf-8")
PY

read -r coord_sha cli_sha expected_embedded_version <<<"$(python3 - "$verified_meta" <<'PY'
import json
import sys

d = json.load(open(sys.argv[1], encoding="utf-8"))
print(d["coordinator_sha256"], d["coordinator_cli_sha256"], d["expected_embedded_version"])
PY
)"

printf '[deploy-pearl-coordinator] Inspecting live host %s...\n' "$host" >&2
ssh "$host" 'bash -s --' "$tag" >"$workdir/preflight.json" <<'EOF'
set -euo pipefail
target_tag="$1"
target_bare="${target_tag#v}"

for marker in \
  /var/lib/malibu-station-updater/active-transaction.json \
  /var/lib/malibu-station-updater/tier2-enforcement-transaction.json \
  /opt/macprovider/.coordinator-deploy-rollback; do
  if sudo test -e "$marker" || sudo test -L "$marker"; then
    printf 'refusing: pending transaction/rollback marker present at %s; reconcile before coordinator-only rollout\n' "$marker" >&2
    exit 1
  fi
done

sudo python3 - <<'PY'
import os
import sys

root = "/opt/macprovider"
txn = os.path.join(root, ".pricing-txn")
if os.path.lexists(txn):
    print(f"refusing: pricing transaction journal present at {txn}; run scripts/catalog-content-release.sh --recover-pricing-txn", file=sys.stderr)
    raise SystemExit(75)
try:
    names = sorted(os.listdir(root))
except OSError as exc:
    print(f"refusing: unable to inspect {root} for pricing journals: {exc}", file=sys.stderr)
    raise SystemExit(1)
for name in names:
    if name.startswith(".pricing-txn.conflict-held."):
        path = os.path.join(root, name)
        print(f"refusing: pricing transaction journal present at {path}; run scripts/catalog-content-release.sh --recover-pricing-txn", file=sys.stderr)
        raise SystemExit(75)
PY

active_updaters="$(systemctl list-units --state=active,activating,reloading,deactivating --no-legend --plain 'mp-update-*' 'malibu-station-updater*.service' 2>/dev/null || true)"
if [ -n "${active_updaters// }" ]; then
  printf 'active updater unit(s) detected:\n%s\n' "$active_updaters" >&2
  exit 1
fi

for unit in macprovider-gateway.service macprovider-gateway@blue.service macprovider-gateway@green.service; do
  state="$(systemctl is-active "$unit" 2>/dev/null || true)"
  case "$state" in
    active|activating|reloading|deactivating)
      printf 'gateway unit %s is %s; use blue/green updater instead of coordinator-only rollout\n' "$unit" "$state" >&2
      exit 1
      ;;
  esac
done

for rev_file in /etc/macprovider/pearl-updater.revoked /etc/macprovider/station-updater.revoked; do
  if sudo test -L "$rev_file"; then
    printf 'refusing symlink revocation file: %s\n' "$rev_file" >&2
    exit 1
  fi
  if sudo test -f "$rev_file"; then
    if sudo python3 - "$rev_file" "$target_tag" "$target_bare" <<'PY'
import pathlib
import sys

rev_path, tag, bare = pathlib.Path(sys.argv[1]), sys.argv[2], sys.argv[3]
for raw in rev_path.read_text(encoding="utf-8").splitlines():
    entry = raw.split("#", 1)[0].strip()
    if entry in (tag, bare):
        raise SystemExit(1)
PY
    then
      :
    else
      printf 'target release %s is listed in revocation file %s\n' "$target_tag" "$rev_file" >&2
      exit 1
    fi
  fi
done

# Coordinator itself binds both provider_port (:8444) and buyer_port (:8443)
# on coordinator-only hosts; neither listener is macprovider-gateway.
h8444="$(curl -sSf --connect-timeout 2 --max-time 5 http://127.0.0.1:8444/healthz)"
h8443="$(curl -sSf --connect-timeout 2 --max-time 5 http://127.0.0.1:8443/healthz)"
sudo python3 - "$h8444" "$h8443" <<'PY'
import json
import pathlib
import sys

p4 = json.loads(sys.argv[1])
p3 = json.loads(sys.argv[2])
for port, payload in ((8444, p4), (8443, p3)):
    if payload.get("status") != "ok":
        raise SystemExit(f"port {port} /healthz status is {payload.get('status')!r}, expected 'ok'")
    if not isinstance(payload.get("version"), str) or not payload.get("version"):
        raise SystemExit(f"port {port} /healthz missing version")
if p4.get("version") != p3.get("version"):
    raise SystemExit(f"/healthz version mismatch between 8444 ({p4.get('version')!r}) and 8443 ({p3.get('version')!r})")

durable_tags = []
for state_file in (
    pathlib.Path("/var/lib/malibu-station-updater/coordinator-only-release.json"),
    pathlib.Path("/var/lib/malibu-station-updater/current-release.json"),
):
    if state_file.is_file() and not state_file.is_symlink():
        try:
            doc = json.loads(state_file.read_text(encoding="utf-8"))
        except Exception:
            continue
        t = doc.get("tag")
        if isinstance(t, str) and t:
            durable_tags.append(t)
if durable_tags:
    p4["durable_tags"] = durable_tags
print(json.dumps(p4))
PY
EOF

live_version="$(python3 - "$workdir/preflight.json" "$tag" <<'PY'
import json
import pathlib
import re
import sys

payload = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
target_tag = sys.argv[2]
ver = payload.get("version", "")
if not isinstance(ver, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._/-]*", ver):
    raise SystemExit(f"invalid coordinator /healthz version: {ver!r}")

semver_prefix_re = re.compile(r"^v([0-9]+)\.([0-9]+)\.([0-9]+)(?:$|[-+])")
target_m = semver_prefix_re.match(target_tag)
if target_m:
    target_t = tuple(int(x) for x in target_m.groups())
    candidates = [ver, *payload.get("durable_tags", [])]
    for candidate in candidates:
        if not isinstance(candidate, str):
            continue
        m = semver_prefix_re.match(candidate)
        if m:
            floor_t = tuple(int(x) for x in m.groups())
            if target_t < floor_t:
                raise SystemExit(f"refusing downgrade from recorded {candidate} to {target_tag}")
print(ver)
PY
)"

schema_json="$workdir/schema-check.json"
schema_err="$workdir/schema-check.err"
schema_ec=0
python3 "$repo_root/scripts/ops/coordinator_schema_check.py" \
  --from "$live_version" \
  --to "$expected_commit" \
  --repo "$repo_root" \
  --json >"$schema_json" 2>"$schema_err" || schema_ec=$?

if [[ "$schema_ec" -ne 0 && "$schema_ec" -ne 1 && "$schema_ec" -ne 2 ]]; then
  cat "$schema_err" >&2 || true
  die "coordinator_schema_check.py exited unexpectedly with code $schema_ec"
fi
if [[ ! -s "$schema_json" ]]; then
  cat "$schema_err" >&2 || true
  die "coordinator_schema_check.py produced no JSON output (exit $schema_ec)"
fi

schema_cls="$(python3 - "$schema_json" <<'PY'
import json
import sys

try:
    data = json.load(open(sys.argv[1], encoding="utf-8"))
except json.JSONDecodeError as exc:
    raise SystemExit(f"invalid schema check JSON: {exc}")
print(data.get("classification", "unknown"))
PY
)" || die "failed to parse schema check output"

db_action=""
case "$db_backup" in
  auto|skip-additive)
    if [[ "$schema_cls" == "unchanged" || "$schema_cls" == "additive" ]]; then
      db_action="skip"
    else
      cat "$schema_json" >&2
      die "schema classification is '$schema_cls' (from $live_version to $expected_commit); refusing to skip DB backup under --db-backup $db_backup, re-run with --db-backup offline-copy"
    fi
    ;;
  offline-copy)
    db_action="offline-copy"
    ;;
esac

# Extract the release commit's coordinator/dist/coordinator.yaml so
# billing.routed_rate_card can be compared and additively synced on Pearl.
release_yaml_local="$workdir/release-coordinator.yaml"
has_release_yaml=false
if [ "$(git -C "$repo_root" cat-file -t "${expected_commit}:coordinator/dist/coordinator.yaml" 2>/dev/null || true)" = "blob" ]; then
  git -C "$repo_root" show "${expected_commit}:coordinator/dist/coordinator.yaml" >"$release_yaml_local"
  chmod 600 "$release_yaml_local"
  has_release_yaml=true
fi

routed_sync_json="$workdir/routed-sync.json"
routed_sync_fetched=false
# fetch_routed_rate_card_diff writes the billing.routed_rate_card diff between
# the release commit and the live host to $routed_sync_json (once per run);
# returns 1 if the live file cannot be read or diffed.
fetch_routed_rate_card_diff() {
  [[ "$routed_sync_fetched" == true ]] && return 0
  if [[ "$has_release_yaml" == true ]]; then
    live_yaml_local="$workdir/live-coordinator.yaml"
    if ssh "$host" 'sudo python3 -c "import os,stat,sys; fd=os.open(\"/opt/macprovider/coordinator.yaml\", os.O_RDONLY|getattr(os,\"O_NOFOLLOW\",0)); st=os.fstat(fd); assert stat.S_ISREG(st.st_mode); w=sys.stdout.buffer.write; (lambda: [w(c) for c in iter(lambda: os.read(fd, 1<<20), b\"\")])(); os.close(fd)"' >"$live_yaml_local"; then
      chmod 600 "$live_yaml_local"
      if ! python3 "$sync_rate_card_helper" diff --release "$release_yaml_local" --live "$live_yaml_local" >"$routed_sync_json"; then
        printf '[deploy-pearl-coordinator] failed to diff billing.routed_rate_card against live host\n' >&2
        return 1
      fi
    else
      printf '[deploy-pearl-coordinator] failed to read live /opt/macprovider/coordinator.yaml for the billing.routed_rate_card diff\n' >&2
      return 1
    fi
  else
    printf '{"skipped":"no coordinator/dist/coordinator.yaml blob at expected commit"}\n' >"$routed_sync_json"
  fi
  routed_sync_fetched=true
}

# Idempotency, first pass (advisory). scripts/ops/coordinator_live_state.py
# owns the decision; it runs here as root over ssh, reporting "not live" while
# either deploy lock is held, and again in the rollout under both locks, which
# is authoritative. A forced deploy skips this unless it is a dry run.
live_state_json="$workdir/live-state.json"
printf '{"live":false,"reasons":["not checked"],"held_timers":[]}\n' >"$live_state_json"
already_live=false
if [[ "$force_redeploy" != "1" || "$dry_run" == true ]]; then
  live_args=(check
    --install-dir /opt/macprovider
    --stats-dir /opt/macprovider-stats
    --state-dir /var/lib/malibu-station-updater
    --proc-root /proc
    --owner-uid 0
    --tag "$tag"
    --commit "$expected_commit"
    --coordinator-sha256 "$coord_sha"
    --cli-sha256 "$cli_sha"
    --probe-lock /run/lock/malibu-station-updater.lock
    --probe-lock /opt/macprovider/.coordinator-deploy.lock)
  while IFS= read -r sidecar_arg; do
    [[ -n "$sidecar_arg" ]] && live_args+=(--sidecar "$sidecar_arg")
  done < <(python3 - "$verified_meta" <<'PY'
import json
import sys

for row in json.load(open(sys.argv[1], encoding="utf-8")).get("sidecars", []):
    print(f"{row['install_name']}:{row['sha256']}")
PY
)
  if ! ssh "$host" 'sudo python3 -I -' "${live_args[@]}" <"$live_state_helper" >"$live_state_json"; then
    printf '[deploy-pearl-coordinator] note: could not check whether %s is already live; the rollout checks again under the lock\n' "$tag" >&2
    printf '{"live":false,"reasons":["live-state check failed"],"held_timers":[]}\n' >"$live_state_json"
  fi
  state_live="$(python3 - "$live_state_json" "$workdir/preflight.json" "$expected_embedded_version" <<'PY'
import json
import sys

try:
    state = json.load(open(sys.argv[1], encoding="utf-8"))
except (OSError, json.JSONDecodeError):
    state = {}
pre = json.load(open(sys.argv[2], encoding="utf-8"))
print("true" if state.get("live") is True and pre.get("version") == sys.argv[3] else "false")
PY
)" || die "failed to evaluate the live-state check"
  if [[ "$state_live" == true ]]; then
    if fetch_routed_rate_card_diff; then
      already_live="$(python3 - "$routed_sync_json" <<'PY'
import json
import sys

d = json.load(open(sys.argv[1], encoding="utf-8"))
print("true" if d.get("skipped") or d.get("additive_count") == 0 else "false")
PY
)" || die "failed to parse the billing.routed_rate_card diff"
    fi
  fi
fi

if [[ "$dry_run" == true ]]; then
  fetch_routed_rate_card_diff || die "billing.routed_rate_card dry-run diff failed"
  python3 - "$tag" "$expected_commit" "$expected_embedded_version" "$live_version" "$schema_cls" "$db_action" "$verified_meta" "$host" "$routed_sync_json" "$already_live" "$force_redeploy" "$live_state_json" <<'PY'
import json
import sys

tag, commit, embedded, live_ver, schema_cls, db_action, meta_path, host, sync_path, already_live, force, state_path = sys.argv[1:]
meta = json.load(open(meta_path, encoding="utf-8"))
sync_info = json.load(open(sync_path, encoding="utf-8"))
try:
    live_state = json.load(open(state_path, encoding="utf-8"))
except (OSError, json.JSONDecodeError):
    live_state = {"live": False, "reasons": ["unreadable live-state output"]}
print(json.dumps({
    "already_live": already_live == "true",
    "force_redeploy": force == "1",
    "would_skip": already_live == "true" and force != "1",
    "live_state": live_state,
    "dry_run": True,
    "host": host,
    "tag": tag,
    "expected_commit": commit,
    "expected_embedded_version": embedded,
    "live_version": live_ver,
    "schema_classification": schema_cls,
    "db_action": db_action,
    "coordinator_sha256": meta["coordinator_sha256"],
    "coordinator_cli_sha256": meta["coordinator_cli_sha256"],
    "sidecars": meta["sidecars"],
    "routed_rate_card_sync": sync_info,
}, indent=2, sort_keys=True))
PY
  exit 0
fi

if [[ "$already_live" == true ]]; then
  python3 - "$live_state_json" <<'PY' >&2
import json
import sys

held = json.load(open(sys.argv[1], encoding="utf-8")).get("held_timers") or []
if held:
    print("[deploy-pearl-coordinator] NOTE: stats sidecar timer(s) disabled (possibly held until stats-migrate completes): " + ", ".join(held))
PY
  printf '[deploy-pearl-coordinator] already at %s (%s); skipping restart (pass --force-redeploy to override)\n' \
    "$tag" "$expected_commit" >&2
  printf '{"result":"already_live","tag":"%s","commit":"%s","embedded_version":"%s"}\n' \
    "$tag" "$expected_commit" "$expected_embedded_version"
  exit 0
fi
if [[ "$force_redeploy" == "1" ]]; then
  printf '[deploy-pearl-coordinator] --force-redeploy given; reinstalling and restarting %s even if it is already live\n' "$tag" >&2
fi

printf '[deploy-pearl-coordinator] Staging binaries on %s (db_action=%s, schema=%s)...\n' \
  "$host" "$db_action" "$schema_cls" >&2

remote_stage="$(ssh "$host" 'd=$(mktemp -d /tmp/malibu-coord-stage.XXXXXX) && chmod 700 "$d" && printf "%s\n" "$d"')"
[[ "$remote_stage" =~ ^/tmp/malibu-coord-stage\.[A-Za-z0-9]+$ ]] ||
  die "unexpected remote stage path: $remote_stage"

scp_files=("$rel_dir/coordinator-linux-amd64" "$rel_dir/coordinator-cli-linux-amd64" "$live_state_helper")
if [[ "$has_release_yaml" == true ]]; then
  scp_files+=("$release_yaml_local" "$sync_rate_card_helper")
fi
sidecar_specs=""
while IFS= read -r spec_line; do
  [[ -z "$spec_line" ]] && continue
  asset_file="${spec_line%%:*}"
  scp_files+=("$rel_dir/$asset_file")
  if [[ -z "$sidecar_specs" ]]; then
    sidecar_specs="$spec_line"
  else
    sidecar_specs="${sidecar_specs},${spec_line}"
  fi
done < <(python3 - "$verified_meta" <<'PY'
import json
import sys

meta = json.load(open(sys.argv[1], encoding="utf-8"))
for row in meta.get("sidecars", []):
    print(f"{row['asset']}:{row['install_name']}:{row['sha256']}")
PY
)

scp -q "${scp_files[@]}" "$host:$remote_stage/"

ssh "$host" 'sudo bash -s --' \
  "$remote_stage" "$tag" "$expected_commit" "$coord_sha" "$cli_sha" "$db_action" "$health_timeout" "$expected_embedded_version" "$schema_cls" "$sidecar_specs" "$allow_config_only_check" "$force_redeploy" <<'EOF'
set -euo pipefail
stage_dir="$1"
tag="$2"
expected_commit="$3"
coord_sha="$4"
cli_sha="$5"
db_action="$6"
health_timeout="$7"
expected_version="$8"
schema_cls="$9"
sidecar_specs="${10:-}"
allow_config_only_check="${11:-0}"
force_redeploy="${12:-0}"

deploy_ok=0
locks_acquired=0
stopped_service=0
swapped_binaries=0
yaml_swapped=0
yaml_bak=""
yaml_owner=""
yaml_mode=""
yaml_orig_sha=""
yaml_merged_sha=""
yaml_staged="/opt/macprovider/coordinator.yaml.sync.tmp"
validate_config_path="/opt/macprovider/coordinator.yaml"
sync_helper="$stage_dir/sync_routed_rate_card.py"
live_state_helper="$stage_dir/coordinator_live_state.py"
release_yaml="$stage_dir/release-coordinator.yaml"
incomplete_db_bak=""
declare -a db_pairs=()
declare -a bin_pairs=()
declare -a quiesced_units=()
declare -a held_sidecar_units=()
declare -a changed_sidecars=()
# Units that open coordinator.db while the coordinator is stopped. They are
# stopped (when active) for the offline copy and restored afterwards. Absent
# units are skipped. Cron jobs cannot be listed here; the copy holds a SQLite
# write lock instead (see locked_offline_copy below).
db_writer_units=(
  stats-billing-mirror.timer stats-billing-mirror.service
  macprovider-archive-rotate.timer macprovider-archive-rotate.service
)

probe_healthz() {
  # Coordinator itself binds both provider_port (:8444) and buyer_port (:8443).
  local h4 h3
  h4="$(curl -sSf --connect-timeout 2 --max-time 5 http://127.0.0.1:8444/healthz 2>/dev/null || true)"
  h3="$(curl -sSf --connect-timeout 2 --max-time 5 http://127.0.0.1:8443/healthz 2>/dev/null || true)"
  if [ -z "$h4" ] || [ -z "$h3" ]; then
    return 1
  fi
  python3 - "$h4" "$h3" "$1" <<'PY' 2>/dev/null
import json
import sys

p4 = json.loads(sys.argv[1])
p3 = json.loads(sys.argv[2])
expected = sys.argv[3]
for payload in (p4, p3):
    if payload.get("status") != "ok":
        raise SystemExit(1)
    if expected and payload.get("version") != expected:
        raise SystemExit(1)
if p4.get("version") != p3.get("version"):
    raise SystemExit(1)
PY
}

# db_file_stat PATH -> "ino:size:mtime_ns/wal_size" (wal_size 0 when absent).
db_file_stat() {
  python3 - "$1" <<'PY'
import os, sys
p = sys.argv[1]
s = os.lstat(p)
try:
    w = os.lstat(p + "-wal").st_size
except FileNotFoundError:
    w = 0
print(f"{s.st_ino}:{s.st_size}:{s.st_mtime_ns}/{w}")
PY
}

# db_unchanged_since PATH RECORDED_STAT RECORDED_SHA256: true only when the
# main file still has the recorded inode/size/mtime, its WAL is absent or
# empty, and its bytes hash to the SHA-256 taken during the locked copy.
db_unchanged_since() {
  local now
  [ -n "${2:-}" ] && [ -n "${3:-}" ] || return 1
  now="$(db_file_stat "$1" 2>/dev/null)" || return 1
  [ "${now%%/*}" = "${2%%/*}" ] && [ "${now##*/}" = "0" ] || return 1
  python3 - "$1" "$3" <<'PY'
import hashlib, os, sys
h = hashlib.sha256()
fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW)
try:
    while True:
        chunk = os.read(fd, 8 << 20)
        if not chunk:
            break
        h.update(chunk)
finally:
    os.close(fd)
raise SystemExit(0 if h.hexdigest() == sys.argv[2] else 1)
PY
}

restore_quiesced_units() {
  local unit
  for unit in "${quiesced_units[@]:-}"; do
    [ -z "$unit" ] && continue
    systemctl start "$unit" || true
  done
}

restore_held_sidecar_units() {
  local hspec h_unit h_enabled h_active
  for hspec in "${held_sidecar_units[@]:-}"; do
    [ -z "$hspec" ] && continue
    IFS='|' read -r h_unit h_enabled h_active <<<"$hspec"
    if [ "$h_enabled" = "enabled" ]; then
      systemctl enable "$h_unit" 2>/dev/null || true
    fi
    if [ "$h_active" = "active" ]; then
      systemctl start "$h_unit" 2>/dev/null || true
    fi
  done
}

on_exit() {
  local rc=$?
  set +e
  if [ "$deploy_ok" -ne 1 ]; then
    echo "[deploy-pearl-coordinator] Failure detected (rc=$rc); cleaning up / rolling back..." >&2
    if [ -n "$incomplete_db_bak" ] && [ -e "$incomplete_db_bak" ]; then
      rm -f -- "$incomplete_db_bak" || true
    fi
    if [ "$yaml_swapped" -eq 1 ] && [ ! -e "$yaml_bak" ] && [ ! -L "$yaml_bak" ]; then
      echo "[deploy-pearl-coordinator] note: no coordinator.yaml backup at $yaml_bak; live YAML was not replaced" >&2
      yaml_swapped=0
    fi
    if [ "$swapped_binaries" -eq 1 ] || [ "$yaml_swapped" -eq 1 ]; then
      journalctl -u macprovider-coordinator.service -n 30 --no-pager >&2 || true
      all_qc_ok=1
      yaml_rollback_ok=1
      if [ "$yaml_swapped" -eq 1 ]; then
        systemctl stop macprovider-coordinator.service || true
        if ! python3 "$sync_helper" restore \
          --live /opt/macprovider/coordinator.yaml \
          --backup "$yaml_bak" \
          --owner "$yaml_owner" \
          --mode "$yaml_mode" \
          --expected-orig-sha256 "$yaml_orig_sha"; then
          echo "ERROR: coordinator.yaml rollback failed; backup kept at $yaml_bak" >&2
          yaml_rollback_ok=0
          all_qc_ok=0
        else
          echo "[deploy-pearl-coordinator] restored /opt/macprovider/coordinator.yaml from $yaml_bak" >&2
        fi
      fi
      if [ "$all_qc_ok" -eq 1 ] && [ "$db_action" = "offline-copy" ] && [ "${#db_pairs[@]}" -gt 0 ]; then
        systemctl stop macprovider-coordinator.service || true
        for u in "${db_writer_units[@]}"; do
          systemctl stop "$u" 2>/dev/null || true
        done
        # Restore only the databases that changed since their backup. A file
        # counts as unchanged only if inode, size and mtime match, its WAL is
        # absent or empty, and its bytes hash to the value taken during the
        # copy; the old binary can then serve it as it is. Each changed file is
        # staged from its backup while the backup's bytes are re-hashed and
        # compared with the hash taken during the copy; nothing is renamed
        # into place unless every staged file verifies.
        declare -a restore_staged=()
        for entry in "${db_pairs[@]}"; do
          IFS='|' read -r db_path db_bak db_owner db_mode db_stat db_sha <<<"$entry"
          if db_unchanged_since "$db_path" "$db_stat" "$db_sha"; then
            echo "[deploy-pearl-coordinator] $db_path unchanged since backup; not restored" >&2
            continue
          fi
          if ! python3 - "$db_bak" "${db_path}.restore.tmp" "$db_owner" "$db_mode" "$db_sha" <<'PY'
import hashlib, os, stat, sys
bak, tmp, owner, mode, want = sys.argv[1:6]
uid, gid = (int(x) for x in owner.split(":"))
try:
    st = os.lstat(tmp)
    os.unlink(tmp)  # removes a planted symlink itself, never its target
except FileNotFoundError:
    pass
h = hashlib.sha256()
src = os.open(bak, os.O_RDONLY | os.O_NOFOLLOW)
try:
    dst = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    try:
        os.fchown(dst, uid, gid)
        os.fchmod(dst, int(mode, 8))
        while True:
            chunk = os.read(src, 8 << 20)
            if not chunk:
                break
            h.update(chunk)
            view = memoryview(chunk)
            while view:
                n = os.write(dst, view)
                view = view[n:]
        os.fsync(dst)
    finally:
        os.close(dst)
finally:
    os.close(src)
if not want or h.hexdigest() != want:
    os.unlink(tmp)
    raise SystemExit(f"backup {bak} does not match the hash taken during the copy")
PY
          then
            echo "ERROR: backup verification failed for $db_bak; refusing DB restore and leaving backups intact" >&2
            all_qc_ok=0
            break
          fi
          restore_staged+=("$db_path")
        done
        if [ "$all_qc_ok" -eq 1 ]; then
          for db_path in "${restore_staged[@]:-}"; do
            [ -z "$db_path" ] && continue
            # rename(2) replaces the entry itself and never follows a symlink;
            # refuse anything at the database path that is not a regular file.
            rm -f -- "${db_path}-wal" "${db_path}-shm" "${db_path}-journal" &&
              python3 -c 'import os, stat, sys
dst = sys.argv[2]
try:
    st = os.lstat(dst)
except FileNotFoundError:
    st = None
if st is not None and not stat.S_ISREG(st.st_mode):
    raise SystemExit(f"refusing restore: {dst} is not a regular file")
os.replace(sys.argv[1], dst)' "${db_path}.restore.tmp" "$db_path" || {
              echo "ERROR: failed restoring $db_path" >&2
              all_qc_ok=0
              break
            }
          done
        else
          for db_path in "${restore_staged[@]:-}"; do
            [ -z "$db_path" ] && continue
            rm -f -- "${db_path}.restore.tmp" 2>/dev/null || true
          done
        fi
      fi
      if [ "$all_qc_ok" -eq 1 ]; then
        for bpair in "${bin_pairs[@]:-}"; do
          [ -z "$bpair" ] && continue
          live_bin="${bpair%|*}"
          bak_bin="${bpair#*|}"
          if [ -f "$bak_bin" ]; then
            mv -f "$bak_bin" "$live_bin" || true
          fi
        done
        systemctl restart macprovider-coordinator.service || true
        restore_held_sidecar_units
        restore_quiesced_units
      else
        # Intentional fail-closed stop: never restart old or new binaries when YAML or DB rollback fails.
        systemctl stop macprovider-coordinator.service || true
        if [ "$yaml_rollback_ok" -ne 1 ]; then
          echo "CRITICAL: coordinator.yaml rollback aborted; leaving macprovider-coordinator.service stopped to prevent config/binary mismatch" >&2
        else
          echo "CRITICAL: DB rollback aborted; leaving macprovider-coordinator.service stopped to prevent split/mutated DB state" >&2
        fi
      fi
    elif [ "$stopped_service" -eq 1 ]; then
      systemctl start macprovider-coordinator.service || true
      restore_held_sidecar_units
      restore_quiesced_units
    else
      restore_held_sidecar_units
      restore_quiesced_units
    fi
  fi
  if [ "$locks_acquired" -eq 1 ]; then
    rm -f /opt/macprovider/coordinator.new /opt/macprovider/coordinator-cli.new "$yaml_staged"
    rm -f /opt/macprovider-stats/*.new 2>/dev/null || true
  fi
  rm -rf -- "$stage_dir"
}
trap on_exit EXIT

mkdir -p /run/lock
python3 - <<'PY'
import os
import stat

nofollow = getattr(os, "O_NOFOLLOW", 0)
for lock_path in ("/run/lock/malibu-station-updater.lock", "/opt/macprovider/.coordinator-deploy.lock"):
    try:
        fd = os.open(lock_path, os.O_RDWR | os.O_CREAT | os.O_EXCL | nofollow, 0o600)
    except FileExistsError:
        fd = os.open(lock_path, os.O_RDWR | nofollow)
    try:
        meta = os.fstat(fd)
        if (
            not stat.S_ISREG(meta.st_mode)
            or meta.st_uid != 0
            or meta.st_gid != 0
            or stat.S_IMODE(meta.st_mode) != 0o600
            or meta.st_nlink != 1
        ):
            raise SystemExit(f"unsafe lock file {lock_path}")
    finally:
        os.close(fd)
PY
exec 8</run/lock/malibu-station-updater.lock
flock -n 8 || { echo "could not lock /run/lock/malibu-station-updater.lock" >&2; exit 1; }
exec 9</opt/macprovider/.coordinator-deploy.lock
flock -n 9 || { echo "could not lock /opt/macprovider/.coordinator-deploy.lock" >&2; exit 1; }
locks_acquired=1

for marker in \
  /var/lib/malibu-station-updater/active-transaction.json \
  /var/lib/malibu-station-updater/tier2-enforcement-transaction.json \
  /opt/macprovider/.coordinator-deploy-rollback; do
  if [ -e "$marker" ] || [ -L "$marker" ]; then
    printf 'refusing: pending transaction/rollback marker %s appeared while acquiring lock\n' "$marker" >&2
    exit 1
  fi
done

python3 - <<'PY'
import os
import sys

root = "/opt/macprovider"
txn = os.path.join(root, ".pricing-txn")
if os.path.lexists(txn):
    print(f"refusing: pricing transaction journal present at {txn}; run scripts/catalog-content-release.sh --recover-pricing-txn", file=sys.stderr)
    raise SystemExit(75)
try:
    names = sorted(os.listdir(root))
except OSError as exc:
    print(f"refusing: unable to inspect {root} for pricing journals: {exc}", file=sys.stderr)
    raise SystemExit(1)
for name in names:
    if name.startswith(".pricing-txn.conflict-held."):
        path = os.path.join(root, name)
        print(f"refusing: pricing transaction journal present at {path}; run scripts/catalog-content-release.sh --recover-pricing-txn", file=sys.stderr)
        raise SystemExit(75)
PY

printf '%s  %s/coordinator-linux-amd64\n' "$coord_sha" "$stage_dir" | sha256sum -c -
printf '%s  %s/coordinator-cli-linux-amd64\n' "$cli_sha" "$stage_dir" | sha256sum -c -

install -o root -g macprovider -m 0750 "$stage_dir/coordinator-linux-amd64" /opt/macprovider/coordinator.new
install -o root -g macprovider -m 0750 "$stage_dir/coordinator-cli-linux-amd64" /opt/macprovider/coordinator-cli.new

if [ -n "$sidecar_specs" ]; then
  IFS=',' read -ra _specs <<<"$sidecar_specs"
  for spec in "${_specs[@]}"; do
    s_asset="${spec%%:*}"
    rest="${spec#*:}"
    s_name="${rest%%:*}"
    s_sha="${rest#*:}"
    printf '%s  %s/%s\n' "$s_sha" "$stage_dir" "$s_asset" | sha256sum -c -
    if [ -d /opt/macprovider-stats ]; then
      s_live="/opt/macprovider-stats/${s_name}"
      # Empty (so reinstalled) unless it is a safely installed regular file.
      cur_sha="$(python3 -I "$live_state_helper" sha256 --owner-uid 0 "$s_live")" || cur_sha=""
      if [ "$cur_sha" != "$s_sha" ]; then
        install -o root -g macprovider-stats -m 0750 "$stage_dir/$s_asset" "${s_live}.new"
        changed_sidecars+=("$s_name")
      fi
    fi
  done
fi

# Stage any additive billing.routed_rate_card rows from the release commit
# before running --validate-boot, so the new binary validates against the
# exact YAML it will run with before anything is mutated or stopped.
# Both deploy locks are already held above (locks_acquired=1); on_exit cleans up $yaml_staged.
if [ -f "$release_yaml" ] && [ -f "$sync_helper" ]; then
  sync_json="$(python3 "$sync_helper" stage \
    --release "$release_yaml" \
    --live /opt/macprovider/coordinator.yaml \
    --staged "$yaml_staged")" || {
    echo "[deploy-pearl-coordinator] ERROR: billing.routed_rate_card sync check failed; nothing was stopped" >&2
    exit 1
  }
  sync_fields="$(python3 - "$sync_json" <<'PY'
import json, sys
d = json.loads(sys.argv[1])
print(
    d.get("additive_count", 0),
    d.get("divergent_count", 0),
    d.get("orig_uid", ""),
    d.get("orig_gid", ""),
    d.get("orig_mode", ""),
    d.get("orig_sha256", ""),
    d.get("merged_sha256", ""),
)
PY
)" || {
    echo "[deploy-pearl-coordinator] ERROR: failed to parse billing.routed_rate_card sync output; nothing was stopped" >&2
    exit 1
  }
  read -r rc_add rc_div rc_uid rc_gid rc_mode rc_orig_sha rc_merged_sha <<<"$sync_fields"
  if [ "$rc_div" -gt 0 ]; then
    python3 - "$sync_json" <<'PY' >&2
import json, sys
d = json.loads(sys.argv[1])
print("[deploy-pearl-coordinator] WARNING: existing billing.routed_rate_card row(s) differ from release commit (kept live untouched): " + ", ".join(d.get("divergent_models", [])))
PY
  fi
  if [ "$rc_add" -gt 0 ]; then
    yaml_owner="${rc_uid}:${rc_gid}"
    yaml_mode="$rc_mode"
    yaml_orig_sha="$rc_orig_sha"
    yaml_merged_sha="$rc_merged_sha"
    validate_config_path="$yaml_staged"
    python3 - "$sync_json" <<'PY' >&2
import json, sys
d = json.loads(sys.argv[1])
print("[deploy-pearl-coordinator] Staged additive billing.routed_rate_card row(s): " + ", ".join(d.get("additive_models", [])))
PY
  fi
elif [ -e "$release_yaml" ] || [ -e "$sync_helper" ]; then
  echo "[deploy-pearl-coordinator] ERROR: incomplete routed_rate_card sync staging (expected both $release_yaml and $sync_helper); nothing was stopped" >&2
  exit 1
else
  echo "[deploy-pearl-coordinator] note: billing.routed_rate_card sync skipped (no release coordinator.yaml/helper staged)" >&2
fi

# Idempotency, second pass (authoritative), under both deploy locks: a run
# that reaches the lock after an earlier run of this release finished must not
# stop the coordinator or take another offline copy. Skip only when no stats
# sidecar differs (changed_sidecars is empty), no routed_rate_card row would
# be added (yaml_orig_sha is empty), /healthz on both ports reports the target
# version, and coordinator_live_state.py finds the installed binaries, the
# running process, its listeners and the release record all match. Markers
# and pricing journals were refused above; on_exit removes the staged files.
if [ "$force_redeploy" != "1" ] && [ "${#changed_sidecars[@]}" -eq 0 ] && [ -z "$yaml_orig_sha" ]; then
  live_args=(check
    --install-dir /opt/macprovider
    --stats-dir /opt/macprovider-stats
    --state-dir /var/lib/malibu-station-updater
    --proc-root /proc
    --owner-uid 0
    --tag "$tag"
    --commit "$expected_commit"
    --coordinator-sha256 "$coord_sha"
    --cli-sha256 "$cli_sha")
  if [ -n "$sidecar_specs" ]; then
    IFS=',' read -ra _live_specs <<<"$sidecar_specs"
    for spec in "${_live_specs[@]}"; do
      rest="${spec#*:}"
      live_args+=(--sidecar "${rest%%:*}:${rest#*:}")
    done
  fi
  live_json="$(python3 -I "$live_state_helper" "${live_args[@]}")" || live_json='{"live":false,"reasons":["live-state check failed"]}'
  if ! probe_healthz "$expected_version"; then
    live_json="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); d["live"]=False; d.setdefault("reasons",[]).append("/healthz does not report the target version on both ports"); print(json.dumps(d))' "$live_json" 2>/dev/null)" ||
      live_json='{"live":false,"reasons":["/healthz does not report the target version on both ports"]}'
  fi
  if python3 -c 'import json,sys; raise SystemExit(0 if json.loads(sys.argv[1]).get("live") is True else 1)' "$live_json" 2>/dev/null; then
    python3 -c 'import json,sys; held=json.loads(sys.argv[1]).get("held_timers") or []
if held: print("[deploy-pearl-coordinator] NOTE: stats sidecar timer(s) disabled (possibly held until stats-migrate completes): " + ", ".join(held))' "$live_json" >&2 || true
    echo "[deploy-pearl-coordinator] already at $tag ($expected_commit); skipping restart (pass --force-redeploy to override)" >&2
    printf '{"result":"already_live","tag":"%s","commit":"%s","embedded_version":"%s"}\n' "$tag" "$expected_commit" "$expected_version"
    deploy_ok=1
    exit 0
  fi
  python3 -c 'import json,sys; r=json.loads(sys.argv[1]).get("reasons") or []
if r: print("[deploy-pearl-coordinator] deploying: " + "; ".join(r))' "$live_json" >&2 || true
fi

# Run the new binary's boot checks against the live config AND the live
# autotune feeds before anything is stopped: --validate-config alone does not
# load the feeds, so a release that rejects a live feed would otherwise only
# fail after the running coordinator was stopped.
# It runs under the live unit's own filesystem restrictions, so a path the
# service could not write to is refused here too.
sandbox_args=(-p WorkingDirectory=/opt/macprovider)
for prop in ProtectSystem ProtectHome PrivateTmp ReadWritePaths ReadOnlyPaths InaccessiblePaths; do
  prop_value="$(systemctl show -p "$prop" --value macprovider-coordinator.service)" || {
    echo "[deploy-pearl-coordinator] ERROR: could not read $prop of the live coordinator unit; nothing was stopped" >&2
    exit 1
  }
  if [ -n "$prop_value" ]; then
    sandbox_args+=(-p "$prop=$prop_value")
  fi
done
run_new_coordinator_check() {
  systemd-run --quiet --wait --pipe --collect \
    -p User=macprovider -p Group=macprovider "${sandbox_args[@]}" \
    -p EnvironmentFile=-/etc/macprovider/coordinator.env \
    -p RuntimeMaxSec=120 \
    /opt/macprovider/coordinator.new "$1" \
    --config "$validate_config_path" \
    --config-overlay /etc/macprovider/coordinator.pearl-overlays.yaml
}
boot_check_rc=0
boot_check_out="$(run_new_coordinator_check --validate-boot 2>&1)" || boot_check_rc=$?
if [ "$boot_check_rc" -ne 0 ]; then
  # Only Go's flag parser reports an unknown flag this way: the exact line,
  # with exit status 2, before any boot check has run.
  if [ "$boot_check_rc" -eq 2 ] &&
    grep -qx 'flag provided but not defined: -validate-boot' <<<"$boot_check_out"; then
    if [ "$allow_config_only_check" != "1" ]; then
      echo "[deploy-pearl-coordinator] ERROR: $tag predates --validate-boot; re-run with --allow-config-only-check to deploy it with only --validate-config; nothing was stopped" >&2
      exit 1
    fi
    echo "[deploy-pearl-coordinator] WARNING: $tag predates --validate-boot; --allow-config-only-check given, using --validate-config (the live autotune feeds are NOT checked before the coordinator is stopped)" >&2
    run_new_coordinator_check --validate-config
  else
    printf '%s\n' "$boot_check_out" | tail -n 20 >&2
    echo "[deploy-pearl-coordinator] ERROR: the new coordinator fails its boot checks against the live config and feeds; nothing was stopped" >&2
    exit 1
  fi
else
  printf '%s\n' "$boot_check_out" | tail -n 1
fi

# A real start reads the trusted-pool manifest witness and replaces it through a
# temp file in the same directory, and exits if either is denied. The old binary
# needs the same file, so a rollback cannot recover from that. --validate-boot
# checks this itself and reports it on a "manifest witness:" line; for a binary
# that predates that (an older tag), check it here as the service user. A
# missing file is left to the coordinator, which has its own rules for it.
witness_path=""
if ! grep -xE 'manifest witness: (ok|not used)' <<<"$boot_check_out"; then
  witness_path="$(python3 - "$validate_config_path" <<'PY'
import pathlib, sys

value = ""
for path in (
    pathlib.Path(sys.argv[1]),
    pathlib.Path("/etc/macprovider/coordinator.pearl-overlays.yaml"),
):
    if not path.is_file():
        continue
    section = ""
    for raw in path.read_text(encoding="utf-8", errors="replace").splitlines():
        line = raw.split("#", 1)[0].rstrip()
        if not line.strip():
            continue
        key, _, val = line.strip().partition(":")
        if not line.startswith(" "):
            section = key.strip()
        elif section == "trusted_pools" and key.strip() == "manifest_acceptance_witness_path":
            value = val.strip().strip("'\"")
print(value)
PY
)"
fi
if [ -n "$witness_path" ]; then
  if ! systemd-run --quiet --wait --pipe --collect \
    -p User=macprovider -p Group=macprovider \
    "${sandbox_args[@]}" \
    -p RuntimeMaxSec=30 \
    /bin/sh -c '
      dir="$(dirname -- "$1")"
      if [ ! -d "$dir" ] || [ ! -w "$dir" ] || [ ! -x "$dir" ]; then
        echo "service user cannot write to $dir" >&2
        exit 1
      fi
      if [ -e "$1" ] && { [ ! -f "$1" ] || [ ! -r "$1" ]; }; then
        echo "service user cannot read $1" >&2
        exit 1
      fi
    ' sh "$witness_path"; then
    echo "[deploy-pearl-coordinator] ERROR: the coordinator could not start with its manifest witness $witness_path; check its owner and mode; nothing was stopped" >&2
    exit 1
  fi
fi

stamp="$(date -u +%Y%m%dT%H%M%SZ)"
coord_bak="/opt/macprovider/coordinator.bak-pre-${tag}-${stamp}"
cli_bak="/opt/macprovider/coordinator-cli.bak-pre-${tag}-${stamp}"
cp -p /opt/macprovider/coordinator "$coord_bak"
cp -p /opt/macprovider/coordinator-cli "$cli_bak"
bin_pairs+=("/opt/macprovider/coordinator|$coord_bak")
bin_pairs+=("/opt/macprovider/coordinator-cli|$cli_bak")

for s_name in "${changed_sidecars[@]:-}"; do
  [ -z "$s_name" ] && continue
  s_timer="${s_name}.timer"
  s_service="${s_name}.service"
  t_enabled="$(systemctl is-enabled "$s_timer" 2>/dev/null || true)"
  t_active="$(systemctl is-active "$s_timer" 2>/dev/null || true)"
  if [ "$t_enabled" = "enabled" ] || [ "$t_active" = "active" ]; then
    held_sidecar_units+=("${s_timer}|${t_enabled}|${t_active}")
    systemctl stop "$s_timer" 2>/dev/null || true
    systemctl disable "$s_timer" 2>/dev/null || true
  fi
  systemctl stop "$s_service" 2>/dev/null || true
  s_live="/opt/macprovider-stats/${s_name}"
  if [ -f "$s_live" ]; then
    s_bak="${s_live}.bak-pre-${tag}-${stamp}"
    cp -p "$s_live" "$s_bak"
    bin_pairs+=("${s_live}|${s_bak}")
  fi
done

if [ "$db_action" = "offline-copy" ]; then
  db_list="$(python3 - <<'PY'
import pathlib

base = pathlib.Path("/opt/macprovider/coordinator.yaml")
overlay = pathlib.Path("/etc/macprovider/coordinator.pearl-overlays.yaml")

def parse_sections(path: pathlib.Path, state: dict[tuple[str, str], str]) -> None:
    if not path.is_file():
        return
    section = ""
    for raw in path.read_text(encoding="utf-8", errors="replace").splitlines():
        no_comment = raw.split("#", 1)[0].rstrip()
        if not no_comment.strip():
            continue
        indent = len(no_comment) - len(no_comment.lstrip(" "))
        stripped = no_comment.strip()
        if indent == 0 and stripped.endswith(":"):
            section = stripped[:-1].strip()
            continue
        if ":" in stripped:
            k, v = stripped.split(":", 1)
            k = k.strip()
            v = v.strip().strip("'\"")
            if k in ("db_path", "sqlite_payout_db_path", "sqlite_path") and v.startswith("/"):
                state[(section, k)] = v

effective: dict[tuple[str, str], str] = {}
parse_sections(base, effective)
parse_sections(overlay, effective)

main_db_str = effective.get(("storage", "db_path")) or "/var/lib/macprovider/coordinator.db"
main_db = pathlib.Path(main_db_str)
candidates = [str(main_db)]
for path_str in effective.values():
    if path_str not in candidates:
        candidates.append(path_str)

db_dir = main_db.parent
for extra in (
    str(main_db) + ".route-snapshots",
    str(db_dir / "coordinator-audit.db"),
    str(db_dir / "provider_connection_events.db"),
    str(db_dir / "relay-blind.db"),
):
    if extra not in candidates:
        candidates.append(extra)

for c in candidates:
    if pathlib.Path(c).is_file():
        print(c)
PY
)"
  if [ -z "${db_list// }" ]; then
    echo "no coordinator SQLite database files found for offline-copy" >&2
    exit 1
  fi

  for q_unit in "${db_writer_units[@]}"; do
    q_state="$(systemctl is-active "$q_unit" 2>/dev/null || true)"
    if [ "$q_state" = "active" ] || [ "$q_state" = "activating" ]; then
      # If already held due to sidecar binary swap, do not auto-restart it on success.
      skip_restore=0
      for hspec in "${held_sidecar_units[@]:-}"; do
        [ -z "$hspec" ] && continue
        if [ "${hspec%%|*}" = "$q_unit" ]; then
          skip_restore=1
          break
        fi
      done
      systemctl stop "$q_unit" 2>/dev/null || true
      if [ "$skip_restore" -eq 0 ]; then
        quiesced_units+=("$q_unit")
      fi
    fi
  done

  stopped_service=1
  systemctl stop macprovider-coordinator.service

  while IFS= read -r db_path; do
    [ -z "$db_path" ] && continue
    rollback_journal="${db_path}-journal"
    if [ -s "$rollback_journal" ]; then
      echo "hot rollback journal present at $rollback_journal" >&2
      exit 1
    fi
    sqlite_bin="/opt/macprovider-tools/sqlite-3.53.2/bin/sqlite3"
    # First checkpoint pass. A writer outside systemd can commit right after
    # it, so a busy or incomplete result is only reported here: the locked
    # copy below checkpoints again and requires an empty WAL under the lock.
    ckpt_out="$("$sqlite_bin" -bail -cmd '.timeout 5000' "$db_path" 'PRAGMA wal_checkpoint(TRUNCATE);' 2>&1)" || {
      echo "[deploy-pearl-coordinator] note: first wal_checkpoint on $db_path did not complete; the locked copy retries" >&2
      ckpt_out="0|-1|-1"
    }
    if ! python3 - "$ckpt_out" "$db_path" <<'PY'
import pathlib
import sys

fields = sys.argv[1].strip().split("|")
db_path = pathlib.Path(sys.argv[2])
if fields == ["0", "-1", "-1"]:
    busy = log_frames = ckpt_frames = 0
else:
    if len(fields) != 3 or not all(f.isdigit() for f in fields):
        raise SystemExit(f"unexpected checkpoint output for {db_path}: {sys.argv[1]!r}")
    busy, log_frames, ckpt_frames = (int(x) for x in fields)
if busy != 0 or log_frames != ckpt_frames:
    raise SystemExit(f"incomplete checkpoint on {db_path}: busy={busy} log={log_frames} ckpt={ckpt_frames}")
wal = db_path.with_name(db_path.name + "-wal")
if wal.exists() and wal.stat().st_size != 0:
    raise SystemExit(f"non-empty WAL remains after checkpoint on {db_path}: {wal.stat().st_size} bytes")
PY
    then
      echo "[deploy-pearl-coordinator] note: WAL on $db_path not empty after the first checkpoint; the locked copy retries" >&2
    fi

    db_owner="$(stat -c '%u:%g' "$db_path")"
    db_mode="$(stat -c '%a' "$db_path")"
    db_bak="${db_path}.bak-pre-${tag}-${stamp}"
    incomplete_db_bak="$db_bak"
    # Copy under a SQLite write lock (BEGIN IMMEDIATE) so a writer outside
    # systemd (for example a cron job) cannot commit mid-copy; it waits or
    # fails instead. The WAL must be empty under the lock; a frame written
    # after the checkpoint above is checkpointed again before copying.
    if ! copy_out="$(python3 - "$db_path" "$db_bak" "$sqlite_bin" <<'PY'
import hashlib, os, pathlib, sqlite3, stat, sys, time
db, bak = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])
wal = db.with_name(db.name + "-wal")
owner = os.lstat(db)
if not stat.S_ISREG(owner.st_mode):
    raise SystemExit(f"{db} is not a regular file")

def stat_line():
    s = os.lstat(db)
    try:
        w = os.lstat(wal).st_size
    except FileNotFoundError:
        w = 0
    return f"{s.st_ino}:{s.st_size}:{s.st_mtime_ns}/{w}"

def copy_and_hash():
    # Root writes the backup: create it exclusively and never through a
    # symlink, set owner and mode on the open descriptor, and hash the bytes
    # as they are copied so a later restore can verify the backup cheaply.
    h = hashlib.sha256()
    src = os.open(db, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        dst = os.open(bak, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        try:
            os.fchown(dst, owner.st_uid, owner.st_gid)
            os.fchmod(dst, 0o600)
            while True:
                chunk = os.read(src, 8 << 20)
                if not chunk:
                    break
                h.update(chunk)
                view = memoryview(chunk)
                while view:
                    n = os.write(dst, view)
                    view = view[n:]
            os.fsync(dst)
            os.utime(dst, ns=(owner.st_atime_ns, owner.st_mtime_ns))
        finally:
            os.close(dst)
    finally:
        os.close(src)
    return h.hexdigest()

last_err = ""
try:
    conn = sqlite3.connect(str(db), timeout=5, isolation_level=None)
except sqlite3.Error as exc:
    raise SystemExit(f"cannot open {db}: {exc}")
try:
    # Checkpoint and take the write lock back to back on one connection, so a
    # writer that keeps committing has (almost) no gap to commit into; retry
    # without sleeping until the WAL is empty under the lock.
    deadline = time.monotonic() + 60
    for attempt in range(200):
        if time.monotonic() > deadline:
            last_err = f"gave up after 60 s ({attempt} attempts); last: {last_err}"
            break
        try:
            conn.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchall()
            conn.execute("BEGIN IMMEDIATE")
        except sqlite3.OperationalError as exc:
            last_err = f"write lock: {exc}"
            time.sleep(0.05)
            continue
        before = stat_line()
        if before.rsplit("/", 1)[1] != "0":
            conn.execute("ROLLBACK")
            last_err = "WAL not empty under the write lock"
            continue
        digest = copy_and_hash()
        after = stat_line()
        conn.execute("ROLLBACK")
        if before != after:
            raise SystemExit(f"database file {db} modified during offline copy")
        print(f"{before} {digest}")
        raise SystemExit(0)
finally:
    conn.close()
raise SystemExit(f"could not copy {db} under a write lock with an empty WAL: {last_err}")
PY
)"; then
      exit 1
    fi
    copy_stat="${copy_out% *}"
    copy_sha="${copy_out##* }"
    sync
    incomplete_db_bak=""
    db_pairs+=("${db_path}|${db_bak}|${db_owner}|${db_mode}|${copy_stat}|${copy_sha}")
  done <<<"$db_list"
fi

if [ -n "$yaml_orig_sha" ]; then
  yaml_bak="/opt/macprovider/coordinator.yaml.bak-pre-${tag}-${stamp}"
  # Arm rollback before commit so a post-replace failure/signal still restores live YAML
  # whenever the backup exists (cmd_commit unlinks backup on pre-replace failure).
  yaml_swapped=1
  if ! python3 "$sync_helper" commit \
    --live /opt/macprovider/coordinator.yaml \
    --staged "$yaml_staged" \
    --backup "$yaml_bak" \
    --expected-orig-sha256 "$yaml_orig_sha" \
    --expected-merged-sha256 "$yaml_merged_sha" >/dev/null; then
    echo "[deploy-pearl-coordinator] ERROR: failed to commit synced /opt/macprovider/coordinator.yaml (see stderr above)" >&2
    exit 1
  fi
  echo "[deploy-pearl-coordinator] Synced additive billing.routed_rate_card row(s) to /opt/macprovider/coordinator.yaml (backup: $yaml_bak)" >&2
fi

swapped_binaries=1
mv -f /opt/macprovider/coordinator.new /opt/macprovider/coordinator
mv -f /opt/macprovider/coordinator-cli.new /opt/macprovider/coordinator-cli
for s_name in "${changed_sidecars[@]:-}"; do
  [ -z "$s_name" ] && continue
  if [ -f "/opt/macprovider-stats/${s_name}.new" ]; then
    mv -f "/opt/macprovider-stats/${s_name}.new" "/opt/macprovider-stats/${s_name}"
  fi
done

restart_rc=0
systemctl restart macprovider-coordinator.service || restart_rc=$?

healthy=0
if [ "$restart_rc" -eq 0 ]; then
  restarts_base="$(systemctl show -p NRestarts --value macprovider-coordinator.service 2>/dev/null || true)"
  for _ in $(seq 1 "$health_timeout"); do
    if probe_healthz "$expected_version"; then
      healthy=1
      break
    fi
    # A unit that systemd has already restarted is crash-looping: stop
    # waiting and roll back now instead of after the full timeout.
    restarts_now="$(systemctl show -p NRestarts --value macprovider-coordinator.service 2>/dev/null || true)"
    if [[ "$restarts_base" =~ ^[0-9]+$ ]] && [[ "$restarts_now" =~ ^[0-9]+$ ]] &&
      [ "$restarts_now" -gt "$restarts_base" ]; then
      echo "coordinator crash-looping (NRestarts $restarts_base -> $restarts_now); rolling back" >&2
      break
    fi
    if [ "$(systemctl show -p ActiveState --value macprovider-coordinator.service 2>/dev/null || true)" = "failed" ]; then
      echo "coordinator unit failed; rolling back" >&2
      break
    fi
    sleep 1
  done
fi

if [ "$healthy" -ne 1 ]; then
  echo "coordinator failed health check on :8444/:8443 within ${health_timeout}s" >&2
  exit 1
fi

restore_quiesced_units
if [ "${#held_sidecar_units[@]}" -gt 0 ]; then
  echo "[deploy-pearl-coordinator] NOTE: held changed stats sidecar timer(s) until stats-migrate completes:" >&2
  printf '  %s\n' "${held_sidecar_units[@]}" >&2
fi

if [ -d /var/lib/malibu-station-updater ]; then
  python3 - "$tag" "$expected_commit" "$expected_version" "$coord_sha" "$cli_sha" "$schema_cls" "$db_action" <<'PY'
import datetime
import json
import os
import pathlib
import sys

tag, commit, embedded, coord_sha, cli_sha, schema_cls, db_action = sys.argv[1:]
state_dir = pathlib.Path("/var/lib/malibu-station-updater")
target = state_dir / "coordinator-only-release.json"
tmp = state_dir / f".coordinator-only-release.json.tmp.{os.getpid()}"
tmp.write_text(json.dumps({
    "schema_version": 1,
    "mode": "coordinator_only",
    "tag": tag,
    "commit": commit,
    "embedded_version": embedded,
    "coordinator_sha256": coord_sha,
    "coordinator_cli_sha256": cli_sha,
    "schema_classification": schema_cls,
    "db_action": db_action,
    "installed_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
}, indent=2, sort_keys=True) + "\n", encoding="utf-8")
os.chmod(tmp, 0o644)
os.replace(tmp, target)
PY
fi

deploy_ok=1
systemctl is-active macprovider-coordinator.service
curl -sSf --connect-timeout 2 --max-time 5 http://127.0.0.1:8444/healthz
echo ""
EOF
