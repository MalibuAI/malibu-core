#!/usr/bin/env bash
set -euo pipefail
export PYTHONDONTWRITEBYTECODE=1

usage() {
  cat >&2 <<'EOF'
usage: scripts/ops/gateway-roll.sh --mode MODE [options]

Safe, fail-closed operator tool for rolling TEE gateway deploys and handoffs.
Refuses `phala cvms stop` (power-off with no drain), never runs `phala deploy`
inside deploy/tee, never passes --confirm-data-wipe, and enforces
`schema_rollback_safe` via scripts/ops/gateway_schema_check.py.

Modes:
  preflight       Run compose pin check, env validation, schema check, optional
                  public image pull check, and primary replication status check.
  fence           POST /admin/replication/fence and verify drained: true and
                  all four journal counters equal 0.
  unfence         POST /admin/replication/unfence on the primary.
  deploy-standby  Stage temp dir and run `phala deploy` for docker-compose.standby.yaml.
  deploy-prod     Stage temp dir and run `phala deploy` for docker-compose.prod.yaml.
  roll            Full standby-update -> fence -> promote -> prod-deploy flow.
                  Promotes --standby-cvm-id onto prod compose.
  rollback        Fail-closed roll back to an older ref; refuses unless
                  schema_rollback_safe is true (no override flag).

Options:
  --mode MODE                  Required mode (see above)
  --primary-url URL            Primary gateway origin (https:// for non-loopback)
  --operator-key-file PATH     File containing operator bearer key (else GATEWAY_OPERATOR_KEY)
  --standby-cvm-id ID          Target standby CVM UUID (for deploy-standby/roll/rollback)
  --prod-cvm-id ID             Target prod CVM UUID (required for deploy-prod; in
                               roll/rollback, if passed, asserted != --standby-cvm-id)
  --standby-env PATH           Path to .env.standby (validated by check_env_file.py)
  --prod-env PATH              Path to .env.prod (validated by check_env_file.py)
  --from-ref REF               Current deployed git ref/commit for schema check
  --to-ref REF                 Target git ref/commit for schema check (must match HEAD
                               for roll/rollback)
  --drain-timeout SECONDS      Fence drain timeout, 1..300 (default: 45)
  --roll-marker PATH           Optional JSON roll marker path for KPI watchdog muting
  --roll-marker-ttl SECONDS    Roll marker TTL, 60..1200 (default: 1200; capped at 1200)
  --roll-target NAME           Target replica label stored in the roll marker (default: standby CVM id)
  --standby-exec-cmd CMD       Optional hook run during roll/rollback to stop standby,
                               run -sync-final, and run -promote-dry-run / -promote.
                               Defense-in-depth refuses cvms stop, --confirm-data-wipe,
                               and `down -v` (cannot fully sanitize arbitrary shell code).
  --phala-bin PATH             Phala CLI executable (default: phala)
  --allow-one-way-migration    Allow --mode roll (NEVER rollback) across a non-additive schema
  --skip-public-check          Skip image_inputs.py check-public during preflight
  --dry-run                    Validate and print planned commands without mutating CVMs
  -h, --help                   Show help
EOF
}

die() {
  printf '[gateway-roll] ERROR: %s\n' "$*" >&2
  exit 1
}

refuse_destructive_cmd() {
  local label="$1"
  local val="$2"
  local norm
  # Defense-in-depth normalization: strip quotes and backslashes so simple evasions
  # like `phala "cvms" stop` or `cv\ms stop` are caught.
  norm="$(printf '%s' "$val" | tr -d "\"'\\")"
  if [[ "$norm" =~ (^|[^A-Za-z0-9_])cvms[[:space:]]+([^|;&]+[[:space:]]+)?stop([^A-Za-z0-9_]|$) ]]; then
    die "$label contains 'cvms stop', which is a power-off with no container drain; refused"
  fi
  if [[ "$norm" == *"--confirm-data-wipe"* ]]; then
    die "$label contains '--confirm-data-wipe'; refused"
  fi
  if [[ "$norm" =~ (^|[^A-Za-z0-9_])down[[:space:]]+([^|;&]+[[:space:]]+)?(-[A-Za-z]*v|--volumes)([^A-Za-z0-9_]|$) ]]; then
    die "$label contains destructive volume removal ('down -v'); refused"
  fi
}

require_value() {
  if [[ "$1" -lt 2 ]]; then
    usage
    die "$2 requires a value"
  fi
}

validate_origin_url() {
  local label="$1"
  local raw="$2"
  python3 -B - "$label" "$raw" <<'PY'
import sys, urllib.parse
label, raw = sys.argv[1], sys.argv[2]
if any(ch.isspace() or ord(ch) < 32 or ord(ch) == 127 or ch == "\\" for ch in raw):
    raise SystemExit(f"{label} must not contain whitespace, control characters, or backslashes")
p = urllib.parse.urlsplit(raw)
try:
    _ = p.port
except ValueError:
    raise SystemExit(f"{label} contains an invalid port")
if (
    p.scheme not in ("http", "https")
    or not p.hostname
    or p.username is not None
    or p.password is not None
    or p.path
    or p.query
    or p.fragment
):
    raise SystemExit(f"{label} must be an http(s)://host[:port] origin without path, query, fragment, or userinfo")
if p.scheme == "http" and p.hostname.lower() not in ("127.0.0.1", "localhost", "::1"):
    raise SystemExit(f"{label} must use https:// for non-loopback hosts")
PY
}

mode=""
primary_url=""
operator_key_file=""
standby_cvm_id=""
prod_cvm_id=""
standby_env=""
prod_env=""
from_ref=""
to_ref=""
drain_timeout="45"
roll_marker=""
roll_marker_ttl="1200"
roll_target=""
standby_exec_cmd=""
phala_bin="phala"
allow_one_way=false
skip_public_check=false
dry_run=false

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode) require_value "$#" "$1"; mode="$2"; shift 2 ;;
    --primary-url) require_value "$#" "$1"; primary_url="${2%/}"; shift 2 ;;
    --operator-key-file) require_value "$#" "$1"; operator_key_file="$2"; shift 2 ;;
    --standby-cvm-id) require_value "$#" "$1"; standby_cvm_id="$2"; shift 2 ;;
    --prod-cvm-id) require_value "$#" "$1"; prod_cvm_id="$2"; shift 2 ;;
    --standby-env) require_value "$#" "$1"; standby_env="$2"; shift 2 ;;
    --prod-env) require_value "$#" "$1"; prod_env="$2"; shift 2 ;;
    --from-ref) require_value "$#" "$1"; from_ref="$2"; shift 2 ;;
    --to-ref) require_value "$#" "$1"; to_ref="$2"; shift 2 ;;
    --drain-timeout) require_value "$#" "$1"; drain_timeout="$2"; shift 2 ;;
    --roll-marker) require_value "$#" "$1"; roll_marker="$2"; shift 2 ;;
    --roll-marker-ttl) require_value "$#" "$1"; roll_marker_ttl="$2"; shift 2 ;;
    --roll-target) require_value "$#" "$1"; roll_target="$2"; shift 2 ;;
    --standby-exec-cmd) require_value "$#" "$1"; standby_exec_cmd="$2"; shift 2 ;;
    --phala-bin) require_value "$#" "$1"; phala_bin="$2"; shift 2 ;;
    --allow-one-way-migration) allow_one_way=true; shift ;;
    --skip-public-check) skip_public_check=true; shift ;;
    --dry-run) dry_run=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage; die "unknown argument: $1" ;;
  esac
done

case "$mode" in
  preflight|fence|unfence|deploy-standby|deploy-prod|roll|rollback) ;;
  *) usage; die "--mode must be preflight, fence, unfence, deploy-standby, deploy-prod, roll, or rollback" ;;
esac

if [[ -n "$phala_bin" ]]; then
  refuse_destructive_cmd "--phala-bin" "$phala_bin"
fi
if [[ -n "$standby_exec_cmd" ]]; then
  refuse_destructive_cmd "--standby-exec-cmd" "$standby_exec_cmd"
fi
if [[ ! "$drain_timeout" =~ ^[0-9]+$ ]] || [ "$drain_timeout" -lt 1 ] || [ "$drain_timeout" -gt 300 ]; then
  die "--drain-timeout must be an integer between 1 and 300"
fi
if [[ ! "$roll_marker_ttl" =~ ^[0-9]+$ ]] || [ "$roll_marker_ttl" -lt 60 ]; then
  die "--roll-marker-ttl must be an integer >= 60"
fi
if [ "$roll_marker_ttl" -gt 1200 ]; then
  roll_marker_ttl="1200"
fi
if [[ -n "$primary_url" ]]; then
  validate_origin_url "--primary-url" "$primary_url"
fi
if [[ "$mode" == "rollback" && "$allow_one_way" == "true" ]]; then
  die "--allow-one-way-migration is not allowed with --mode rollback (restore a pre-upgrade -export-db backup instead)"
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "$script_dir/../.." && pwd -P)"
tee_dir="$repo_root/deploy/tee"

tmp_root="$(mktemp -d)"
chmod 0700 "$tmp_root"
marker_written=false
fenced_this_run=false

remove_roll_marker() {
  [[ -n "$roll_marker" && "$marker_written" == "true" ]] || return 0
  rm -f "$roll_marker"
  marker_written=false
  printf '[gateway-roll] removed roll marker %s\n' "$roll_marker"
}

cleanup() {
  local rc=$?
  remove_roll_marker || true
  rm -rf "$tmp_root" || true
  if [[ "$rc" -ne 0 && "$fenced_this_run" == "true" ]]; then
    printf '[gateway-roll] WARNING: primary remains FENCED. Check promotion state before calling --mode unfence to avoid split-brain.\n' >&2
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

validate_env_file() {
  local compose_file="$1"
  local env_file="$2"
  [[ -n "$env_file" ]] || die "env file path is required for $compose_file"
  [[ -e "$env_file" && ! -L "$env_file" && -f "$env_file" && -r "$env_file" ]] || \
    die "env file must be a readable regular non-symlink file: $env_file"
  env -u GATEWAY_OPERATOR_KEY python3 -B "$tee_dir/check_env_file.py" "$compose_file" "$env_file"
}

validate_cvm_id() {
  local label="$1"
  local cid="$2"
  [[ -n "$cid" ]] || die "$label is required"
  [[ "$cid" =~ ^[A-Za-z0-9][A-Za-z0-9-]{5,127}$ ]] || die "$label has invalid characters"
}

read_operator_key() {
  if [[ -n "$operator_key_file" ]]; then
    [[ -f "$operator_key_file" && ! -L "$operator_key_file" && -r "$operator_key_file" ]] || \
      die "--operator-key-file must be a readable regular non-symlink file"
    python3 -B - "$operator_key_file" <<'PY'
import os, stat, sys
path = sys.argv[1]
fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode):
        raise SystemExit("--operator-key-file must be a regular file")
    with os.fdopen(fd, "r", encoding="utf-8") as f:
        raw = f.read()
except SystemExit:
    raise
except Exception as e:
    raise SystemExit(f"cannot read --operator-key-file: {type(e).__name__}")
if raw.endswith("\r\n"):
    raw = raw[:-2]
elif raw.endswith("\n"):
    raw = raw[:-1]
if any(ch in raw for ch in ("\r", "\n", "\x00", '"', "\\")):
    raise SystemExit("operator key contains disallowed control, quote, or backslash characters")
sys.stdout.write(raw)
PY
  else
    local env_key="${GATEWAY_OPERATOR_KEY:-}"
    if [[ "$env_key" == *$'\n'* || "$env_key" == *$'\r'* || "$env_key" == *'"'* || "$env_key" == *'\'* ]]; then
      die "operator key contains disallowed control, quote, or backslash characters"
    fi
    printf '%s' "$env_key"
  fi
}

curl_with_auth() {
  local method="$1"
  local url="$2"
  local body="${3:-}"
  local out_file="$4"
  local key
  key="$(read_operator_key)"
  [[ -n "$key" ]] || die "operator key required (--operator-key-file or GATEWAY_OPERATOR_KEY)"
  local cfg="$tmp_root/curl-auth.cfg"
  (
    umask 077
    printf 'header = "Authorization: Bearer %s"\n' "$key" > "$cfg"
  )
  local code
  if [[ -n "$body" ]]; then
    code="$(curl -q -sS -o "$out_file" -w '%{http_code}' -K "$cfg" -X "$method" -H 'Content-Type: application/json' --data "$body" --max-time "$((drain_timeout + 15))" "$url")"
  else
    code="$(curl -q -sS -o "$out_file" -w '%{http_code}' -K "$cfg" -X "$method" --max-time 20 "$url")"
  fi
  rm -f "$cfg"
  printf '%s' "$code"
}

write_roll_marker() {
  local target_label="$1"
  [[ -n "$roll_marker" ]] || return 0
  if [[ -L "$roll_marker" ]]; then
    die "--roll-marker must not be a symlink: $roll_marker"
  fi
  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN write roll marker %s (target=%s, mode=%s, ttl=%ss)\n' "$roll_marker" "$target_label" "$mode" "$roll_marker_ttl"
    return 0
  fi
  marker_written=true
  if ! python3 -B - "$roll_marker" "$target_label" "$mode" "$roll_marker_ttl" <<'PY'
import datetime as dt, json, os, sys, tempfile
path, target, mode, ttl = sys.argv[1], sys.argv[2], sys.argv[3], min(int(sys.argv[4]), 1200)
parent = os.path.dirname(os.path.abspath(path))
if not os.path.isdir(parent):
    raise SystemExit(f"roll marker parent directory does not exist: {parent}")
if os.path.islink(path):
    raise SystemExit(f"roll marker path must not be a symlink: {path}")
now = dt.datetime.now(dt.timezone.utc)
payload = {
    "target": target,
    "mode": mode,
    "started_at": now.isoformat(timespec="seconds"),
    "expires_at": (now + dt.timedelta(seconds=ttl)).isoformat(timespec="seconds"),
    "ttl_seconds": ttl,
}
tmp_path = ""
try:
    with tempfile.NamedTemporaryFile(
        mode="w",
        encoding="utf-8",
        dir=parent,
        prefix=".roll-marker.",
        suffix=".tmp",
        delete=False,
    ) as f:
        tmp_path = f.name
        json.dump(payload, f, indent=2, sort_keys=True)
        f.write("\n")
        f.flush()
        os.fchmod(f.fileno(), 0o644)
    os.replace(tmp_path, path)
except Exception:
    if tmp_path:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
    raise
PY
  then
    marker_written=false
    die "failed to write roll marker $roll_marker"
  fi
  printf '[gateway-roll] wrote roll marker %s (target=%s, ttl=%ss)\n' "$roll_marker" "$target_label" "$roll_marker_ttl"
}

check_working_tree_matches_to_ref() {
  local target_commit head_commit
  target_commit="$(git -C "$repo_root" rev-parse --verify --end-of-options "${to_ref}^{commit}")" || \
    die "cannot resolve --to-ref $to_ref"
  head_commit="$(git -C "$repo_root" rev-parse HEAD)" || die "cannot resolve HEAD"
  if [[ "$head_commit" != "$target_commit" ]]; then
    die "working tree HEAD ($head_commit) does not match --to-ref ($target_commit); checkout --to-ref before running --mode $mode"
  fi
  local dirty
  dirty="$(git -C "$repo_root" status --porcelain -- \
    deploy/tee/docker-compose.prod.yaml \
    deploy/tee/docker-compose.standby.yaml \
    deploy/tee/phala.prod.toml \
    deploy/tee/phala.standby.toml \
    deploy/tee/pre-launch.sh)"
  if [[ -n "$dirty" ]]; then
    die "uncommitted changes in deploy/tee compose/phala/pre-launch files; refusing --mode $mode"
  fi
}

check_schema_gate() {
  if [[ -n "$from_ref" && -z "$to_ref" ]] || [[ -z "$from_ref" && -n "$to_ref" ]]; then
    die "both --from-ref and --to-ref are required for schema checking"
  fi
  [[ -n "$from_ref" && -n "$to_ref" ]] || return 0
  local chk_from="$from_ref"
  local chk_to="$to_ref"
  # For rollback, check whether older target (--to-ref) can safely reopen a DB
  # migrated by the newer running binary (--from-ref).
  if [[ "$mode" == "rollback" ]]; then
    chk_from="$to_ref"
    chk_to="$from_ref"
  fi
  local out_file="$tmp_root/schema-check.json"
  local rc=0
  env -u GATEWAY_OPERATOR_KEY python3 -B "$script_dir/gateway_schema_check.py" \
    --repo "$repo_root" --from="$chk_from" --to="$chk_to" --json > "$out_file" || rc=$?
  local parsed safe cls
  if ! parsed="$(python3 -B - "$out_file" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
safe = "true" if d.get("schema_rollback_safe") is True else "false"
cls = str(d.get("classification", "unknown"))
print(f"{safe}\t{cls}")
PY
)"; then
    die "gateway_schema_check.py did not produce valid JSON (rc=$rc)"
  fi
  safe="${parsed%%$'\t'*}"
  cls="${parsed#*$'\t'}"
  printf '[gateway-roll] schema check %s -> %s: classification=%s schema_rollback_safe=%s\n' "$chk_from" "$chk_to" "$cls" "$safe"
  if [[ "$rc" -ne 0 || "$safe" != "true" ]]; then
    python3 -B - "$out_file" <<'PY' || true
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    for r in json.load(f).get("reasons", []):
        print("  reason:", r, file=sys.stderr)
PY
    if [[ "$mode" == "rollback" ]]; then
      die "rollback refused: schema is not rollback-safe ($cls, rc=$rc)"
    fi
    if [[ "$mode" == "roll" && "$allow_one_way" != "true" ]]; then
      die "roll refused: non-additive or unknown schema ($cls, rc=$rc); take an -export-db backup and pass --allow-one-way-migration for a planned maintenance window"
    fi
    if [[ "$allow_one_way" == "true" ]]; then
      printf '[gateway-roll] WARNING: proceeding across non-additive schema (%s) under --allow-one-way-migration\n' "$cls" >&2
    fi
  fi
}

check_primary_status() {
  [[ -n "$primary_url" ]] || die "--primary-url is required"
  local resp_file="$tmp_root/repl-status.json"
  local code
  code="$(curl_with_auth GET "$primary_url/admin/replication/status" "" "$resp_file")"
  [[ "$code" == "200" ]] || die "GET $primary_url/admin/replication/status returned HTTP $code"
  python3 -B - "$resp_file" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
if d.get("ok") is not True:
    raise SystemExit("replication status ok != true")
if d.get("role") != "primary":
    raise SystemExit(f"expected role=primary, got {d.get('role')!r}")
if d.get("fenced") is not False:
    raise SystemExit(f"primary is not unfenced (fenced={d.get('fenced')!r})")
if d.get("draining") is not False:
    raise SystemExit(f"primary is draining or unknown (draining={d.get('draining')!r})")
for k in ("journal_pending", "journal_quarantined", "journal_malformed", "journal_torn_tails"):
    v = d.get(k)
    if v is not None and (type(v) is not int or v != 0):
        print(f"[gateway-roll] WARNING: primary {k}={v!r} before roll", file=sys.stderr)
print("[gateway-roll] primary status OK (role=primary, fenced=false, draining=false)")
PY
}

do_fence() {
  [[ -n "$primary_url" ]] || die "--primary-url is required for fence"
  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/fence (drain_timeout_seconds=%s)\n' "$primary_url" "$drain_timeout"
    printf '[gateway-roll] DRY-RUN verify drained=true and journal_{pending,quarantined,malformed,torn_tails}==0\n'
    return 0
  fi
  local resp_file="$tmp_root/fence.json"
  local code
  fenced_this_run=true
  code="$(curl_with_auth POST "$primary_url/admin/replication/fence" "{\"drain_timeout_seconds\":$drain_timeout}" "$resp_file")"
  if [[ "$code" != "200" ]]; then
    python3 -B - "$resp_file" "$code" <<'PY' >&2 || true
import json, sys
path, code = sys.argv[1], sys.argv[2]
try:
    with open(path, encoding="utf-8") as f:
        d = json.load(f)
except Exception:
    raise SystemExit(0)
if isinstance(d, dict):
    fields = ("error", "fenced", "drained", "in_flight", "background_writers_in_flight",
              "journal_pending", "journal_quarantined", "journal_malformed", "journal_torn_tails")
    summary = ", ".join(f"{k}={d.get(k)!r}" for k in fields if k in d)
    print(f"[gateway-roll] fence HTTP {code} details: {summary}", file=sys.stderr)
PY
    die "POST /admin/replication/fence returned HTTP $code"
  fi
  python3 -B - "$resp_file" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
counters = ("journal_pending", "journal_quarantined", "journal_malformed", "journal_torn_tails")
if d.get("drained") is not True:
    raise SystemExit(f"fence did not drain cleanly: drained={d.get('drained')!r}")
for k in counters:
    v = d.get(k)
    if type(v) is not int or v != 0:
        raise SystemExit(f"fence journal not clean: {k}={v!r} (expected int 0)")
print("[gateway-roll] primary fenced and drained (all 4 journal counters == 0)")
PY
}

do_unfence() {
  [[ -n "$primary_url" ]] || die "--primary-url is required for unfence"
  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/unfence\n' "$primary_url"
    return 0
  fi
  local resp_file="$tmp_root/unfence.json"
  local code
  code="$(curl_with_auth POST "$primary_url/admin/replication/unfence" "{}" "$resp_file")"
  [[ "$code" == "200" ]] || die "POST /admin/replication/unfence returned HTTP $code"
  fenced_this_run=false
  printf '[gateway-roll] primary unfenced\n'
}

stage_and_deploy() {
  local role="$1"
  local cvm_id="$2"
  local env_file="$3"
  local phala_src compose_name
  if [[ "$role" == "standby" ]]; then
    phala_src="phala.standby.toml"
    compose_name="docker-compose.standby.yaml"
  else
    phala_src="phala.prod.toml"
    compose_name="docker-compose.prod.yaml"
  fi
  validate_cvm_id "--${role}-cvm-id" "$cvm_id"
  validate_env_file "$tee_dir/$compose_name" "$env_file"
  env -u GATEWAY_OPERATOR_KEY python3 -B "$repo_root/scripts/check_tee_compose.py" --require-pinned

  local env_abs
  env_abs="$(cd "$(dirname "$env_file")" && pwd -P)/$(basename "$env_file")"
  local stage_dir="$tmp_root/stage-$role"
  mkdir -p "$stage_dir"
  chmod 0700 "$stage_dir"
  cp "$tee_dir/$phala_src" "$stage_dir/phala.toml"
  cp "$tee_dir/$compose_name" "$stage_dir/$compose_name"
  cp "$tee_dir/pre-launch.sh" "$stage_dir/pre-launch.sh"

  [[ "$(cd "$stage_dir" && pwd -P)" != "$(cd "$tee_dir" && pwd -P)" ]] || die "refusing to run phala deploy inside deploy/tee"

  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN (cd %s && %s deploy -e <redacted-env> --pre-launch-script pre-launch.sh --cvm-id %s --wait)\n' "$stage_dir" "$phala_bin" "$cvm_id"
    return 0
  fi

  printf '[gateway-roll] deploying %s compose to CVM %s from temp dir\n' "$role" "$cvm_id"
  (
    cd "$stage_dir"
    env -u GATEWAY_OPERATOR_KEY "$phala_bin" deploy -e "$env_abs" --pre-launch-script pre-launch.sh --cvm-id "$cvm_id" --wait
  )
}

run_preflight() {
  env -u GATEWAY_OPERATOR_KEY python3 -B "$repo_root/scripts/check_tee_compose.py" --require-pinned
  if [[ -n "$standby_env" ]]; then
    validate_env_file "$tee_dir/docker-compose.standby.yaml" "$standby_env"
  fi
  if [[ -n "$prod_env" ]]; then
    validate_env_file "$tee_dir/docker-compose.prod.yaml" "$prod_env"
  fi
  check_schema_gate
  if [[ "$skip_public_check" != "true" ]]; then
    env -u GATEWAY_OPERATOR_KEY python3 -B - "$tee_dir" <<'PY'
import pathlib, sys
tee_dir = pathlib.Path(sys.argv[1])
sys.path.insert(0, str(tee_dir))
import image_inputs
standby_text = (tee_dir / "docker-compose.standby.yaml").read_text(encoding="utf-8")
pins = image_inputs.read_pins(standby_text)
if len(pins.get("gateway", [])) != 1:
    raise SystemExit(f"standby compose needs exactly one pinned gateway image line, found {len(pins.get('gateway', []))}")
errs = image_inputs.check_public([("malibuai/malibu-core-gateway", pins["gateway"][0])])
if errs:
    raise SystemExit("\n".join(errs))
print("[gateway-roll] standby gateway image is publicly pullable")
PY
    env -u GATEWAY_OPERATOR_KEY python3 -B -P "$tee_dir/image_inputs.py" check-public --compose "$tee_dir/docker-compose.prod.yaml"
  fi
  if [[ -n "$primary_url" ]]; then
    local op_key=""
    if [[ -n "$operator_key_file" || -n "${GATEWAY_OPERATOR_KEY:-}" ]]; then
      op_key="$(read_operator_key)"
    fi
    if [[ "$dry_run" == "true" && -z "$op_key" ]]; then
      printf '[gateway-roll] DRY-RUN skip live primary status check (no operator key provided)\n'
    else
      check_primary_status
    fi
  fi
}

verify_post_roll() {
  local attempt hz_code
  for attempt in 1 2 3 4 5 6; do
    hz_code="$(curl -q -sS -o /dev/null -w '%{http_code}' --max-time 15 "$primary_url/healthz" || true)"
    [[ -n "$hz_code" ]] || hz_code="000"
    if [[ "$hz_code" == "200" ]] && ( check_primary_status ); then
      printf '[gateway-roll] post-roll %s/healthz OK (200) and primary unfenced\n' "$primary_url"
      return 0
    fi
    sleep 5
  done
  die "post-roll verification failed on $primary_url (last /healthz HTTP $hz_code or primary still fenced)"
}

case "$mode" in
  preflight)
    run_preflight
    ;;
  fence)
    do_fence
    ;;
  unfence)
    do_unfence
    ;;
  deploy-standby)
    validate_cvm_id "--standby-cvm-id" "$standby_cvm_id"
    validate_env_file "$tee_dir/docker-compose.standby.yaml" "$standby_env"
    target_lbl="${roll_target:-$standby_cvm_id}"
    write_roll_marker "$target_lbl"
    stage_and_deploy standby "$standby_cvm_id" "$standby_env"
    remove_roll_marker
    ;;
  deploy-prod)
    stage_and_deploy prod "$prod_cvm_id" "$prod_env"
    if [[ -n "$roll_marker" && -f "$roll_marker" && ! -L "$roll_marker" ]]; then
      if [[ "$dry_run" == "true" ]]; then
        printf '[gateway-roll] DRY-RUN remove roll marker %s\n' "$roll_marker"
      else
        rm -f "$roll_marker"
        printf '[gateway-roll] removed roll marker %s\n' "$roll_marker"
      fi
    fi
    ;;
  roll|rollback)
    [[ -n "$from_ref" && -n "$to_ref" ]] || die "--from-ref and --to-ref are required for --mode $mode"
    [[ -n "$primary_url" ]] || die "--primary-url is required for --mode $mode"
    validate_cvm_id "--standby-cvm-id" "$standby_cvm_id"
    if [[ -n "$prod_cvm_id" ]]; then
      validate_cvm_id "--prod-cvm-id" "$prod_cvm_id"
      if [[ "$(printf '%s' "$prod_cvm_id" | tr '[:upper:]' '[:lower:]')" == "$(printf '%s' "$standby_cvm_id" | tr '[:upper:]' '[:lower:]')" ]]; then
        die "--standby-cvm-id must differ from --prod-cvm-id during --mode $mode"
      fi
    fi
    validate_env_file "$tee_dir/docker-compose.standby.yaml" "$standby_env"
    validate_env_file "$tee_dir/docker-compose.prod.yaml" "$prod_env"
    check_working_tree_matches_to_ref
    run_preflight
    target_lbl="${roll_target:-$standby_cvm_id}"
    write_roll_marker "$target_lbl"
    stage_and_deploy standby "$standby_cvm_id" "$standby_env"
    do_fence
    if [[ "$dry_run" == "true" ]]; then
      printf '[gateway-roll] DRY-RUN standby promotion steps (keep netns running; never run phala cvms stop):\n'
      printf '  1. stop standby gateway container cleanly\n'
      printf '  2. docker compose --env-file %s -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -sync-final\n' "$standby_env"
      printf '  3. docker compose --env-file %s -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -promote-dry-run\n' "$standby_env"
      printf '  4. docker compose --env-file %s -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -promote\n' "$standby_env"
      stage_and_deploy prod "$standby_cvm_id" "$prod_env"
      printf '[gateway-roll] DRY-RUN verify %s/healthz returns 200 and /admin/replication/status reports fenced=false\n' "$primary_url"
      remove_roll_marker
      exit 0
    fi
    if [[ -n "$standby_exec_cmd" ]]; then
      printf '[gateway-roll] running standby sync-final and promote hook\n'
      env -u GATEWAY_OPERATOR_KEY bash -c "$standby_exec_cmd"
    else
      die "standby fenced and updated; run stop -> -sync-final -> -promote-dry-run -> -promote with --env-file $standby_env (see deploy/tee/README.md), then re-run with --mode deploy-prod --prod-cvm-id $standby_cvm_id"
    fi
    stage_and_deploy prod "$standby_cvm_id" "$prod_env"
    verify_post_roll
    fenced_this_run=false
    remove_roll_marker
    ;;
esac
