#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage: scripts/ops/deploy-pearl-coordinator.sh --tag vX.Y.Z --expected-commit SHA [options]

Deploy a verified signed Pearl runtime coordinator release (`coordinator` and
`coordinator-cli`) to a coordinator-only host (where buyer gateway runs
externally on Phala TEE), skipping slow SQLite backups for unchanged/additive
coordinator schemas and never running live online `sqlite3 .backup`.

Options:
  --tag TAG                       Release tag, vX.Y.Z (required)
  --expected-commit SHA           40-hex commit SHA expected in pearl-release.json (required)
  --host TARGET                   SSH host target (default: $PEARL_SSH)
  --repository OWNER/REPO         GitHub repo (default: MalibuAI/malibu-core)
  --db-backup MODE                auto | skip-additive | offline-copy (default: auto)
  --skip-db-backup-reason TEXT    Required if --db-backup skip-additive overrides non_additive/unknown
  --release-dir DIR               Use already-downloaded release directory
  --health-timeout SECONDS        Loopback /healthz wait timeout, 10..600 (default: 90)
  --dry-run                       Verify release, schema diff, and print plan without changing host
  -h, --help                      Show help
EOF
}

die() {
  printf '[deploy-pearl-coordinator] ERROR: %s\n' "$*" >&2
  exit 1
}

tag=""
expected_commit=""
host="${PEARL_SSH:-}"
repository="MalibuAI/malibu-core"
db_backup="auto"
skip_db_backup_reason=""
release_dir=""
health_timeout="90"
dry_run=false

while [[ $# -gt 0 ]]; do
  case "$1" in
    --tag)
      tag="${2:-}"
      shift 2
      ;;
    --expected-commit)
      expected_commit="${2:-}"
      shift 2
      ;;
    --host)
      host="${2:-}"
      shift 2
      ;;
    --repository)
      repository="${2:-}"
      shift 2
      ;;
    --db-backup)
      db_backup="${2:-}"
      shift 2
      ;;
    --skip-db-backup-reason)
      skip_db_backup_reason="${2:-}"
      shift 2
      ;;
    --release-dir)
      release_dir="${2:-}"
      shift 2
      ;;
    --health-timeout)
      health_timeout="${2:-}"
      shift 2
      ;;
    --dry-run)
      dry_run=true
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
  [[ -d "$release_dir" && ! -L "$release_dir" ]] || die "--release-dir must be an existing directory"
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "$script_dir/../.." && pwd -P)"
pub_key="$repo_root/ops/station-updater/release-signing-public.pem"
[[ -f "$pub_key" && ! -L "$pub_key" ]] || die "release signing public key missing: $pub_key"

command -v openssl >/dev/null 2>&1 || die "openssl CLI is required locally"
command -v python3 >/dev/null 2>&1 || die "python3 is required locally"
command -v ssh >/dev/null 2>&1 || die "ssh is required locally"
command -v scp >/dev/null 2>&1 || die "scp is required locally"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/pearl-coord-deploy.XXXXXX")"
cleanup() {
  rm -rf "$workdir"
}
trap cleanup EXIT

if [[ -n "$release_dir" ]]; then
  rel_dir="$release_dir"
else
  command -v gh >/dev/null 2>&1 || die "gh CLI is required unless --release-dir is supplied"
  rel_dir="$workdir/release"
  mkdir -p "$rel_dir"
  printf '[deploy-pearl-coordinator] Downloading signed release %s from %s...\n' "$tag" "$repository" >&2
  gh release download "$tag" \
    --repo "$repository" \
    --dir "$rel_dir" \
    --pattern "pearl-release.json" \
    --pattern "pearl-release.json.sig" \
    --pattern "checksums.txt" \
    --pattern "checksums.txt.sig" \
    --pattern "coordinator-linux-amd64" \
    --pattern "coordinator-cli-linux-amd64" \
    --pattern "gateway-linux-amd64"
fi

printf '[deploy-pearl-coordinator] Verifying release signatures and checksums...\n' >&2
bash "$repo_root/scripts/verify-station-runtime-release.sh" \
  --tag "$tag" \
  --expected-commit "$expected_commit" \
  --repository "$repository" \
  --release-dir "$rel_dir"

openssl dgst -sha256 -verify "$pub_key" \
  -signature "$rel_dir/pearl-release.json.sig" \
  "$rel_dir/pearl-release.json" >/dev/null ||
  die "pearl-release.json signature verification failed"

openssl dgst -sha256 -verify "$pub_key" \
  -signature "$rel_dir/checksums.txt.sig" \
  "$rel_dir/checksums.txt" >/dev/null ||
  die "checksums.txt signature verification failed"

verified_vars="$(python3 - "$rel_dir" "$tag" "$expected_commit" "$repository" <<'PY'
import hashlib
import json
import pathlib
import re
import sys

rel_dir = pathlib.Path(sys.argv[1])
tag, commit, repo = sys.argv[2:5]
meta = json.loads((rel_dir / "pearl-release.json").read_text(encoding="utf-8"))
if meta.get("tag") != tag or meta.get("commit") != commit or meta.get("repository") != repo:
    raise SystemExit("pearl-release.json identity mismatch")

coord = meta["components"]["coordinator"]
cli = meta["operator_artifacts"]["coordinator_cli"]
coord_asset = rel_dir / "coordinator-linux-amd64"
cli_asset = rel_dir / "coordinator-cli-linux-amd64"
coord_sha = hashlib.sha256(coord_asset.read_bytes()).hexdigest()
cli_sha = hashlib.sha256(cli_asset.read_bytes()).hexdigest()
if coord.get("sha256") != coord_sha or cli.get("sha256") != cli_sha:
    raise SystemExit("asset digest mismatch against pearl-release.json")

checksums = {}
for line in (rel_dir / "checksums.txt").read_text(encoding="utf-8").splitlines():
    parts = line.strip().split()
    if len(parts) == 2:
        checksums[parts[1].removeprefix("*")] = parts[0]
if checksums.get("coordinator-linux-amd64") != coord_sha or checksums.get("coordinator-cli-linux-amd64") != cli_sha:
    raise SystemExit("asset digest mismatch against checksums.txt")

embedded = coord.get("embedded_version") or tag
if not isinstance(embedded, str) or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", embedded):
    raise SystemExit(f"invalid embedded_version: {embedded!r}")

print(f"{coord_sha}\t{cli_sha}\t{embedded}")
PY
)"
IFS=$'\t' read -r coord_sha cli_sha expected_embedded_version <<<"$verified_vars"

printf '[deploy-pearl-coordinator] Inspecting live host %s...\n' "$host" >&2
preflight_json="$(ssh "$host" 'bash -s' <<'EOF'
set -euo pipefail
for unit in macprovider-gateway.service macprovider-gateway@blue.service macprovider-gateway@green.service; do
  state="$(systemctl is-active "$unit" 2>/dev/null || true)"
  if [ "$state" = "active" ] || [ "$state" = "activating" ]; then
    printf 'gateway unit %s is %s; use blue/green updater instead of coordinator-only rollout\n' "$unit" "$state" >&2
    exit 1
  fi
done
curl -sSf http://127.0.0.1:8443/healthz
EOF
)"

live_version="$(python3 - "$preflight_json" <<'PY'
import json
import sys

payload = json.loads(sys.argv[1])
ver = payload.get("version")
if not isinstance(ver, str) or not ver:
    raise SystemExit("coordinator /healthz missing version field")
print(ver)
PY
)"

schema_json="$workdir/schema-check.json"
schema_ec=0
python3 "$repo_root/scripts/ops/coordinator_schema_check.py" \
  --from "$live_version" \
  --to "$expected_commit" \
  --repo "$repo_root" \
  --json >"$schema_json" || schema_ec=$?

schema_cls="$(python3 - "$schema_json" <<'PY'
import json
import sys

print(json.load(open(sys.argv[1], encoding="utf-8")).get("classification", "unknown"))
PY
)"

db_action=""
case "$db_backup" in
  auto)
    if [[ "$schema_cls" == "unchanged" || "$schema_cls" == "additive" ]]; then
      db_action="skip"
    else
      cat "$schema_json" >&2
      die "schema classification is '$schema_cls' (from $live_version to $expected_commit); re-run with --db-backup offline-copy (or --db-backup skip-additive --skip-db-backup-reason \"...\")"
    fi
    ;;
  skip-additive)
    if [[ "$schema_cls" != "unchanged" && "$schema_cls" != "additive" ]] && [[ -z "${skip_db_backup_reason// }" ]]; then
      cat "$schema_json" >&2
      die "--db-backup skip-additive on '$schema_cls' schema requires non-empty --skip-db-backup-reason"
    fi
    db_action="skip"
    ;;
  offline-copy)
    db_action="offline-copy"
    ;;
esac

if [[ "$dry_run" == true ]]; then
  python3 - "$tag" "$expected_commit" "$expected_embedded_version" "$live_version" "$schema_cls" "$db_action" "$coord_sha" "$cli_sha" "$host" <<'PY'
import json
import sys

tag, commit, embedded, live_ver, schema_cls, db_action, coord_sha, cli_sha, host = sys.argv[1:]
print(json.dumps({
    "dry_run": True,
    "host": host,
    "tag": tag,
    "expected_commit": commit,
    "expected_embedded_version": embedded,
    "live_version": live_ver,
    "schema_classification": schema_cls,
    "db_action": db_action,
    "coordinator_sha256": coord_sha,
    "coordinator_cli_sha256": cli_sha,
}, indent=2, sort_keys=True))
PY
  exit 0
fi

printf '[deploy-pearl-coordinator] Staging binaries on %s (db_action=%s, schema=%s)...\n' \
  "$host" "$db_action" "$schema_cls" >&2

remote_stage="$(ssh "$host" 'd=$(mktemp -d /tmp/malibu-coord-stage.XXXXXX) && chmod 700 "$d" && printf "%s\n" "$d"')"
cleanup_remote_stage() {
  rm -rf "$workdir"
  if [[ -n "${remote_stage:-}" ]]; then
    ssh "$host" 'rm -rf -- "$1"' _ "$remote_stage" >/dev/null 2>&1 || true
  fi
}
trap cleanup_remote_stage EXIT

scp -q "$rel_dir/coordinator-linux-amd64" "$rel_dir/coordinator-cli-linux-amd64" "$host:$remote_stage/"

ssh "$host" 'bash -s --' \
  "$remote_stage" "$tag" "$coord_sha" "$cli_sha" "$db_action" "$health_timeout" "$expected_embedded_version" <<'EOF'
set -euo pipefail
stage_dir="$1"
tag="$2"
coord_sha="$3"
cli_sha="$4"
db_action="$5"
health_timeout="$6"
expected_version="$7"

cleanup() {
  rm -rf -- "$stage_dir"
}
trap cleanup EXIT

chmod 0750 "$stage_dir/coordinator-linux-amd64" "$stage_dir/coordinator-cli-linux-amd64"
printf '%s  %s/coordinator-linux-amd64\n' "$coord_sha" "$stage_dir" | sha256sum -c -
printf '%s  %s/coordinator-cli-linux-amd64\n' "$cli_sha" "$stage_dir" | sha256sum -c -

sudo /bin/sh -c 'set -a; . /etc/macprovider/coordinator.env; set +a; exec "$1" --validate-config --config /opt/macprovider/coordinator.yaml --config-overlay /etc/macprovider/coordinator.pearl-overlays.yaml' \
  _ "$stage_dir/coordinator-linux-amd64"

stamp="$(date -u +%Y%m%dT%H%M%SZ)"
coord_bak="/opt/macprovider/coordinator.bak-pre-${tag}-${stamp}"
cli_bak="/opt/macprovider/coordinator-cli.bak-pre-${tag}-${stamp}"
sudo cp -p /opt/macprovider/coordinator "$coord_bak"
sudo cp -p /opt/macprovider/coordinator-cli "$cli_bak"

if [ "$db_action" = "offline-copy" ]; then
  sudo systemctl stop macprovider-coordinator.service
  db_path="/var/lib/macprovider/coordinator.db"
  rollback_journal="${db_path}-journal"
  if [ -s "$rollback_journal" ]; then
    echo "hot rollback journal present at $rollback_journal" >&2
    sudo systemctl start macprovider-coordinator.service || true
    exit 1
  fi
  ckpt_out="$(sudo /opt/macprovider-tools/sqlite-3.53.2/bin/sqlite3 -bail -cmd '.timeout 5000' "$db_path" 'PRAGMA wal_checkpoint(TRUNCATE);')"
  case "$ckpt_out" in
    0\|*) ;;
    *)
      echo "wal_checkpoint did not return busy=0: $ckpt_out" >&2
      sudo systemctl start macprovider-coordinator.service || true
      exit 1
      ;;
  esac
  db_bak="${db_path}.bak-pre-${tag}-${stamp}"
  sudo cp -p "$db_path" "$db_bak"
  sudo chmod 0600 "$db_bak"
  sync
fi

sudo install -o root -g macprovider -m 0750 "$stage_dir/coordinator-linux-amd64" /opt/macprovider/coordinator.new
sudo install -o root -g macprovider -m 0750 "$stage_dir/coordinator-cli-linux-amd64" /opt/macprovider/coordinator-cli.new
sudo mv -f /opt/macprovider/coordinator.new /opt/macprovider/coordinator
sudo mv -f /opt/macprovider/coordinator-cli.new /opt/macprovider/coordinator-cli

sudo systemctl restart macprovider-coordinator.service

healthy=0
for _ in $(seq 1 "$health_timeout"); do
  body="$(curl -sSf http://127.0.0.1:8443/healthz 2>/dev/null || true)"
  if [ -n "$body" ] && python3 - "$body" "$expected_version" <<'PY' 2>/dev/null
import json
import sys

payload = json.loads(sys.argv[1])
if payload.get("status") != "ok":
    raise SystemExit(1)
if payload.get("version") != sys.argv[2]:
    raise SystemExit(1)
PY
  then
    healthy=1
    printf '%s\n' "$body"
    break
  fi
  sleep 1
done

if [ "$healthy" -ne 1 ]; then
  echo "coordinator failed health check within ${health_timeout}s; restoring binaries..." >&2
  sudo journalctl -u macprovider-coordinator.service -n 30 --no-pager >&2 || true
  sudo mv -f "$coord_bak" /opt/macprovider/coordinator
  sudo mv -f "$cli_bak" /opt/macprovider/coordinator-cli
  sudo systemctl restart macprovider-coordinator.service || true
  exit 1
fi

systemctl is-active macprovider-coordinator.service
EOF
