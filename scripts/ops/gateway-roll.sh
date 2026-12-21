#!/usr/bin/env bash
set -euo pipefail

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
  fence           POST /admin/replication/fence and wait until drained: true and
                  all four journal counters equal 0.
  unfence         POST /admin/replication/unfence on the primary.
  deploy-standby  Stage temp dir and run `phala deploy` for docker-compose.standby.yaml.
  deploy-prod     Stage temp dir and run `phala deploy` for docker-compose.prod.yaml.
  roll            Full standby-update -> fence -> promote -> prod-deploy flow.
  rollback        Fail-closed roll back to an older ref; refuses unless
                  schema_rollback_safe is true (no override flag).

Options:
  --mode MODE                  Required mode (see above)
  --primary-url URL            Primary gateway origin (e.g. https://api.malibu.tech)
  --operator-key-file PATH     File containing operator bearer key (else GATEWAY_OPERATOR_KEY)
  --standby-cvm-id ID          Target standby CVM UUID (for deploy-standby/roll/rollback)
  --prod-cvm-id ID             Target prod CVM UUID (for deploy-prod/roll/rollback)
  --standby-env PATH           Path to .env.standby (validated by check_env_file.py)
  --prod-env PATH              Path to .env.prod (validated by check_env_file.py)
  --from-ref REF               Current deployed git ref/commit for schema check
  --to-ref REF                 Target git ref/commit for schema check
  --drain-timeout SECONDS      Fence drain timeout, 1..300 (default: 45)
  --roll-marker PATH           Optional JSON roll marker path for KPI watchdog muting
  --roll-marker-ttl SECONDS    Roll marker TTL, 60..1200 (default: 1200; capped at 1200)
  --roll-target NAME           Target replica label stored in the roll marker (default: standby CVM id)
  --standby-exec-cmd CMD       Optional hook run during roll/rollback to stop standby,
                               run -sync-final, and run -promote-dry-run / -promote.
                               Any command containing `cvms stop` is unconditionally refused.
  --phala-bin PATH             Phala CLI executable (default: phala)
  --allow-one-way-migration    Allow --mode roll (NEVER rollback) across a non-additive schema
  --skip-public-check          Skip build-images.sh check-public during preflight
  --dry-run                    Validate and print planned commands without mutating CVMs
  -h, --help                   Show help
EOF
}

die() {
  printf '[gateway-roll] ERROR: %s\n' "$*" >&2
  exit 1
}

refuse_cvms_stop() {
  local label="$1"
  local val="$2"
  if [[ "$val" =~ (^|[^A-Za-z0-9_])cvms[[:space:]]+stop([^A-Za-z0-9_]|$) ]] || \
     [[ "$val" =~ phala[[:space:]].*cvms[[:space:]]+stop ]]; then
    die "$label contains 'cvms stop', which is a power-off with no container drain; refused"
  fi
}

require_value() {
  if [[ "$1" -lt 2 ]]; then
    usage
    die "$2 requires a value"
  fi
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
  refuse_cvms_stop "--phala-bin" "$phala_bin"
fi
if [[ -n "$standby_exec_cmd" ]]; then
  refuse_cvms_stop "--standby-exec-cmd" "$standby_exec_cmd"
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
if [[ -n "$primary_url" && ! "$primary_url" =~ ^https?://[A-Za-z0-9.:-]+$ ]]; then
  die "--primary-url must be an http(s)://host[:port] origin without path or query"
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

cleanup() {
  rm -rf "$tmp_root"
}
trap cleanup EXIT

validate_env_file() {
  local compose_file="$1"
  local env_file="$2"
  [[ -n "$env_file" ]] || die "env file path is required for $compose_file"
  [[ -e "$env_file" && ! -L "$env_file" && -f "$env_file" && -r "$env_file" ]] || \
    die "env file must be a readable regular non-symlink file: $env_file"
  python3 "$tee_dir/check_env_file.py" "$compose_file" "$env_file"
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
    tr -d '\r\n' < "$operator_key_file"
  else
    printf '%s' "${GATEWAY_OPERATOR_KEY:-}"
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
  if [[ "$key" == *$'\n'* || "$key" == *$'\r'* || "$key" == *'"'* ]]; then
    die "operator key contains disallowed control or quote characters"
  fi
  local cfg="$tmp_root/curl-auth.cfg"
  (
    umask 077
    printf 'header = "Authorization: Bearer %s"\n' "$key" > "$cfg"
  )
  local code
  if [[ -n "$body" ]]; then
    code="$(curl -sS -o "$out_file" -w '%{http_code}' -K "$cfg" -X "$method" -H 'Content-Type: application/json' --data "$body" --max-time "$((drain_timeout + 15))" "$url")"
  else
    code="$(curl -sS -o "$out_file" -w '%{http_code}' -K "$cfg" -X "$method" --max-time 20 "$url")"
  fi
  rm -f "$cfg"
  printf '%s' "$code"
}

write_roll_marker() {
  local target_label="$1"
  [[ -n "$roll_marker" ]] || return 0
  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN write roll marker %s (target=%s, mode=%s, ttl=%ss)\n' "$roll_marker" "$target_label" "$mode" "$roll_marker_ttl"
    return 0
  fi
  python3 - "$roll_marker" "$target_label" "$mode" "$roll_marker_ttl" <<'PY'
import datetime as dt, json, os, sys
path, target, mode, ttl = sys.argv[1], sys.argv[2], sys.argv[3], min(int(sys.argv[4]), 1200)
now = dt.datetime.now(dt.timezone.utc)
payload = {
    "target": target,
    "mode": mode,
    "started_at": now.isoformat(timespec="seconds"),
    "expires_at": (now + dt.timedelta(seconds=ttl)).isoformat(timespec="seconds"),
    "ttl_seconds": ttl,
}
tmp = f"{path}.tmp.{os.getpid()}"
with open(tmp, "w", encoding="utf-8") as f:
    json.dump(payload, f, indent=2, sort_keys=True)
    f.write("\n")
os.chmod(tmp, 0o644)
os.replace(tmp, path)
PY
  marker_written=true
  printf '[gateway-roll] wrote roll marker %s (target=%s, ttl=%ss)\n' "$roll_marker" "$target_label" "$roll_marker_ttl"
}

remove_roll_marker() {
  [[ -n "$roll_marker" && "$marker_written" == "true" ]] || return 0
  rm -f "$roll_marker"
  marker_written=false
  printf '[gateway-roll] removed roll marker %s\n' "$roll_marker"
}

check_schema_gate() {
  [[ -n "$from_ref" && -n "$to_ref" ]] || return 0
  local out_file="$tmp_root/schema-check.json"
  local rc=0
  python3 "$script_dir/gateway_schema_check.py" --repo "$repo_root" --from "$from_ref" --to "$to_ref" --json > "$out_file" || rc=$?
  local safe cls
  safe="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print("true" if d.get("schema_rollback_safe") else "false")' "$out_file")"
  cls="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("classification","unknown"))' "$out_file")"
  printf '[gateway-roll] schema check %s -> %s: classification=%s schema_rollback_safe=%s\n' "$from_ref" "$to_ref" "$cls" "$safe"
  if [[ "$safe" != "true" ]]; then
    python3 -c 'import json,sys; [print("  reason:", r, file=sys.stderr) for r in json.load(open(sys.argv[1])).get("reasons", [])]' "$out_file"
    if [[ "$mode" == "rollback" ]]; then
      die "rollback refused: schema is not rollback-safe ($cls, rc=$rc)"
    fi
    if [[ "$mode" == "roll" && "$allow_one_way" != "true" ]]; then
      die "roll refused: non-additive or unknown schema ($cls, rc=$rc); take an -export-db backup and pass --allow-one-way-migration for a planned D8 window"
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
  python3 - "$resp_file" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
if d.get("ok") is not True:
    raise SystemExit("replication status ok != true")
if d.get("role") != "primary":
    raise SystemExit(f"expected role=primary, got {d.get('role')!r}")
if d.get("fenced") is True:
    raise SystemExit("primary is already fenced")
if d.get("draining") is True:
    raise SystemExit("primary is draining")
print("[gateway-roll] primary status OK (role=primary, fenced=false, draining=false)")
PY
}

do_fence() {
  [[ -n "$primary_url" ]] || die "--primary-url is required for fence"
  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/fence (drain_timeout_seconds=%s)\n' "$primary_url" "$drain_timeout"
    printf '[gateway-roll] DRY-RUN wait for drained=true and journal_{pending,quarantined,malformed,torn_tails}==0\n'
    return 0
  fi
  local resp_file="$tmp_root/fence.json"
  local code
  code="$(curl_with_auth POST "$primary_url/admin/replication/fence" "{\"drain_timeout_seconds\":$drain_timeout}" "$resp_file")"
  [[ "$code" == "200" ]] || die "POST /admin/replication/fence returned HTTP $code"
  python3 - "$resp_file" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
counters = ("journal_pending", "journal_quarantined", "journal_malformed", "journal_torn_tails")
if d.get("drained") is not True:
    raise SystemExit(f"fence did not drain cleanly: drained={d.get('drained')!r}")
for k in counters:
    v = d.get(k)
    if v != 0:
        raise SystemExit(f"fence journal not clean: {k}={v!r} (expected 0)")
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
  python3 "$repo_root/scripts/check_tee_compose.py" --require-pinned

  local env_abs
  env_abs="$(cd "$(dirname "$env_file")" && pwd -P)/$(basename "$env_file")"
  local stage_dir="$tmp_root/stage-$role"
  mkdir -p "$stage_dir"
  chmod 0700 "$stage_dir"
  cp "$tee_dir/$phala_src" "$stage_dir/phala.toml"
  cp "$tee_dir/$compose_name" "$stage_dir/$compose_name"
  cp "$tee_dir/pre-launch.sh" "$stage_dir/pre-launch.sh"

  # Double-check we never run phala deploy inside deploy/tee.
  [[ "$(cd "$stage_dir" && pwd -P)" != "$(cd "$tee_dir" && pwd -P)" ]] || die "refusing to run phala deploy inside deploy/tee"

  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN (cd %s && %s deploy -e <redacted-env> --pre-launch-script pre-launch.sh --cvm-id %s --wait)\n' "$stage_dir" "$phala_bin" "$cvm_id"
    return 0
  fi

  printf '[gateway-roll] deploying %s compose to CVM %s from temp dir\n' "$role" "$cvm_id"
  (
    cd "$stage_dir"
    "$phala_bin" deploy -e "$env_abs" --pre-launch-script pre-launch.sh --cvm-id "$cvm_id" --wait
  )
}

run_preflight() {
  python3 "$repo_root/scripts/check_tee_compose.py" --require-pinned
  if [[ -n "$standby_env" ]]; then
    validate_env_file "$tee_dir/docker-compose.standby.yaml" "$standby_env"
  fi
  if [[ -n "$prod_env" ]]; then
    validate_env_file "$tee_dir/docker-compose.prod.yaml" "$prod_env"
  fi
  check_schema_gate
  if [[ "$skip_public_check" != "true" ]]; then
    bash "$tee_dir/build-images.sh" check-public
  fi
  if [[ -n "$primary_url" ]]; then
    if [[ "$dry_run" == "true" && -z "$(read_operator_key)" ]]; then
      printf '[gateway-roll] DRY-RUN skip live primary status check (no operator key provided)\n'
    else
      check_primary_status
    fi
  fi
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
    ;;
  roll|rollback)
    [[ -n "$from_ref" && -n "$to_ref" ]] || die "--from-ref and --to-ref are required for --mode $mode"
    [[ -n "$primary_url" ]] || die "--primary-url is required for --mode $mode"
    validate_cvm_id "--standby-cvm-id" "$standby_cvm_id"
    validate_env_file "$tee_dir/docker-compose.standby.yaml" "$standby_env"
    validate_env_file "$tee_dir/docker-compose.prod.yaml" "$prod_env"
    run_preflight
    target_lbl="${roll_target:-$standby_cvm_id}"
    write_roll_marker "$target_lbl"
    stage_and_deploy standby "$standby_cvm_id" "$standby_env"
    do_fence
    if [[ "$dry_run" == "true" ]]; then
      printf '[gateway-roll] DRY-RUN standby promotion steps (keep netns running; never run phala cvms stop):\n'
      printf '  1. stop standby gateway container cleanly\n'
      printf '  2. docker compose --env-file .env.standby -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -sync-final\n'
      printf '  3. docker compose --env-file .env.standby -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -promote-dry-run\n'
      printf '  4. docker compose --env-file .env.standby -f docker-compose.standby.yaml run --rm --no-deps gateway -config /etc/malibu/gateway.yaml -promote\n'
      stage_and_deploy prod "$standby_cvm_id" "$prod_env"
      printf '[gateway-roll] DRY-RUN verify %s/healthz returns 200\n' "${primary_url:-https://api.malibu.tech}"
      remove_roll_marker
      exit 0
    fi
    if [[ -n "$standby_exec_cmd" ]]; then
      printf '[gateway-roll] running standby sync-final and promote hook\n'
      bash -c "$standby_exec_cmd"
    else
      die "standby fenced and updated; run stop -> -sync-final -> -promote-dry-run -> -promote with --env-file .env.standby (see deploy/tee/README.md), then re-run with --mode deploy-prod --prod-cvm-id $standby_cvm_id"
    fi
    stage_and_deploy prod "$standby_cvm_id" "$prod_env"
    if [[ -n "$primary_url" ]]; then
      hz_code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 15 "$primary_url/healthz")"
      [[ "$hz_code" == "200" ]] || die "post-roll $primary_url/healthz returned HTTP $hz_code"
      printf '[gateway-roll] post-roll %s/healthz OK (200)\n' "$primary_url"
    fi
    remove_roll_marker
    ;;
esac
