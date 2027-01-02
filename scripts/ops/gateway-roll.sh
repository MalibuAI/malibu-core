#!/usr/bin/env bash
set -euo pipefail
# Never trace: this script holds operator keys in shell variables.
set +x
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
                  public image pull check and Caddyfile parse check (the pinned
                  Caddy image, when docker is installed), and primary
                  replication status check.
  fence           POST /admin/replication/fence on --primary-instance-url and
                  verify drained: true and all four journal counters equal 0.
  unfence         POST /admin/replication/unfence on --primary-instance-url.
  deploy-standby  Stage temp dir and run `phala deploy` for docker-compose.standby.yaml.
  deploy-prod     Stage temp dir and run `phala deploy` for docker-compose.prod.yaml.
  demote-primary  POST /admin/replication/demote-reset on a fenced+drained primary
                  after verifying its exact database generations.
  switch          Swap the roles of two running gateways that use the automatic
                  role; nothing is deployed or restarted by this script:
                  preflight -> hash the databases and let the standby catch up
                  while the primary serves -> fence -> promote -> wait until the new primary
                  serves -> demote-reset the old one -> wait until it follows ->
                  multi-probe public verify. Until the standby was promoted, a
                  failure or an interrupt unfences the primary again. When it
                  is unknown whether the promotion happened, the primary stays
                  fenced and the script says what to check.
  roll            Full standby-update -> fence -> promote -> prod-deploy ->
                  verify B -> demote-reset & standby A -> multi-probe public verify.
                  Promotes --standby-cvm-id onto prod compose.
  rollback        Fail-closed roll back to an older ref; refuses unless
                  schema_rollback_safe is true (no override flag).
  manifest-check  Check that the target's compose_hash and confinement hash are
                  listed in the signed enclave release manifest (see below).
  manifest-publish
                  manifest-check; when not listed, sign manifest v(N+1) in a
                  temporary worktree of --malibu-repo, open a PR on
                  MalibuAI/malibu and wait until the site serves it. It never
                  merges that PR.
  lock-acquire    Acquire or renew the machine-wide gateway deploy session lease
                  (no gateway keys or URLs required).
  lock-release    Release the machine-wide gateway deploy session lease (fails
                  closed if held by another owner without --force-break-lock).
  lock-status     Print active process lock and session lease status as JSON.

Enclave release manifest gate: pinned Malibu apps stop chatting with an
enclave whose compose_hash and confinement hash are not listed in
https://malibu.tech/.well-known/malibu-enclave-releases.json (Ed25519-signed),
that the signed deny list revokes, or whose app-id, KMS or dstack image differ
from sdk/reference/malibu-tee-reference.json. Before --mode switch hands
traffic to the standby, the script measures the standby (its dstack guest
agent Worker.Info, tied to its instance id) and refuses unless all of that
holds; any fetch or verify failure also refuses. --mode roll and rollback put
a compose live that cannot be measured first and need
--allow-unlisted-compose-hash. --mode deploy-prod needs --standby-url (checked
to answer as the standby) and then reports whether a switch will pass.
Typical release:
  deploy-prod onto the standby -> manifest-publish (same --standby-url) ->
  merge the PR it opens -> switch (the gate passes once the site serves it).

Options:
  --mode MODE                  Required mode (see above)
  --primary-url URL            Public primary gateway origin (https:// for non-loopback).
                               Used only for GET /healthz and GET /admin/replication/status.
  --primary-instance-url URL   Current primary instance :8080 origin. Required for every
                               control call on the primary (fence, unfence, demote-reset):
                               the public origin does not serve those routes.
  --standby-url URL            Standby instance :8080 origin (for zero-SSH HTTP promote)
  --replication-key-file PATH  File with the replication key, sent on control calls
                               (fence, unfence, promote, demote-reset) and on the
                               status read that proves it before a fence; else
                               GATEWAY_REPLICATION_KEY
  --monitor-key-file PATH      File with the read-only monitor key, sent on status
                               reads; else GATEWAY_ADMIN_READ_KEY. When no monitor
                               key is given for a target, its replication key
                               reads status.
  --primary-replication-key-file PATH, --standby-replication-key-file PATH,
  --primary-monitor-key-file PATH, --standby-monitor-key-file PATH
                               Per-target key files, for instances that hold
                               different keys; they take precedence for their
                               target. "primary" is the CVM behind
                               --primary-instance-url (and behind --primary-url
                               before promotion), "standby" the CVM behind
                               --standby-url (and behind --primary-url after
                               promotion).
  --primary-operator-key-file PATH, --standby-operator-key-file PATH
                               Transition only: the single key of an instance that
                               still accepts one key on every route. Used only
                               with --allow-transition-key.
  --allow-transition-key       Allow the per-target single key above to be sent to
                               its target, after that target answered 401 to the
                               scoped key or when no scoped key was given. Each use
                               prints one line that names the key class. Drop this
                               flag and the two options after the roll that brings
                               the scoped keys to every instance.

Keys: every key file given is checked once at startup (regular file, no
symlink, one line; a scoped key holds at least 32 bytes) and a bad one stops
the script before any request. A call presents only the key of its own class
for its own target. Keys of one target are never sent to the other, and the
GATEWAY_OPERATOR_KEY environment variable is not read.
  --standby-cvm-id ID          Target standby CVM UUID (for deploy-standby/roll/rollback)
  --prod-cvm-id ID             Target prod CVM UUID (required for deploy-prod and zero-SSH roll)
  --standby-env PATH           Path to .env.standby (validated by check_env_file.py)
  --prod-env PATH              Path to .env.prod (validated by check_env_file.py)
  --former-primary-standby-env PATH  Standby .env for demoting former primary onto standby compose
  --peer-env PATH              The other gateway CVM's env file (with both CVMs on
                               docker-compose.prod.yaml, the other CVM's .env.prod).
                               Compared with the deployed env for the same relay buyer
                               reference; required by deploy-prod and deploy-standby
                               when the deployed env sets MALIBU_RELAY_BUYER_REF_SECRET
                               or MALIBU_RELAY_BASE_URLS. Every mode given two or more
                               env files compares them.
  --from-ref REF               Current deployed git ref/commit for schema check
  --to-ref REF                 Target git ref/commit for schema check (must match HEAD
                               for roll/rollback)
  --drain-timeout SECONDS      Fence drain timeout, 1..300 (default: 45)
  --skip-full-hash             Fence without the full hash before it, when that hash cannot
                               finish (needs a primary that has this option)
  --force                      With the automatic role, after checking the other gateway,
                               because accepted writes could be lost: --mode unfence
                               although it does not answer as a standby;
                               --mode demote-primary of a held gateway although the
                               other one did not take over from it
  --accept-pending-journal     For --mode demote-primary on a held gateway: go on although
                               its settlement journal holds unsettled effects (the
                               journal is kept)
  --roll-marker PATH           Optional JSON roll marker path for KPI watchdog muting
  --roll-marker-ssh HOST       Optional SSH target host where --roll-marker is written/removed
  --roll-marker-ttl SECONDS    Roll marker TTL, 60..1200 (default: 1200; capped at 1200)
  --roll-target NAME           Target replica label stored in the roll marker (default: standby CVM id)
  --standby-exec-cmd CMD       Legacy hook run when --standby-url is omitted.
                               Defense-in-depth refuses cvms stop, --confirm-data-wipe,
                               and `down -v` (cannot fully sanitize arbitrary shell code).
  --phala-bin PATH             Phala CLI executable (default: phala)
  --ssh-bin PATH               SSH executable for --roll-marker-ssh (default: ssh)
  --allow-one-way-migration    Allow --mode roll or switch (NEVER rollback) across a non-additive schema
  --skip-public-check          Skip the checks that pull images during preflight
                               (image_inputs.py check-public, check_tee_caddyfile.py)
  --dry-run                    Validate and print planned commands without mutating CVMs
  --target-attestation-url URL The standby CVM's measurement, read with GET: its dstack
                               guest agent /prpc/Worker.Info. Default for switch,
                               deploy-prod and manifest-publish when --standby-url is
                               https://<instance-id>-8080.<domain>:
                               https://<instance-id>-8090.<domain>/prpc/Worker.Info.
  --target-phala-cvm-id ID     The standby CVM's Phala Cloud UUID (with or without
                               hyphens). Measures it live via the Phala Cloud API
                               /api/v1/cvms/<id>/attestation using PHALA_CLOUD_API_KEY
                               or ~/.phala-cloud/credentials.json (mode 0600).
  --phala-credentials-file PATH
                               Optional Phala Cloud credentials JSON path (mode 0600)
                               used with --target-phala-cvm-id.
  --target-attestation-file PATH
                               The same document saved byte for byte
                               (manifest-publish, manifest-check, preflight; not
                               switch, which measures live).
  --standby-instance-id HEX    The standby's dstack instance id; the measured document
                               must come from it, and deploy-prod checks that
                               --prod-cvm-id is it. Default (and must match): the
                               first label of --standby-url when it is
                               <instance-id>-8080.
  --target-compose-hash HEX    manifest-check / preflight only: check a given hash.
  --target-confinement-hash HEX
                               With --target-compose-hash; default: the
                               TEE_ROUTER_CONFINEMENT_HASH of docker-compose.prod.yaml.
  --manifest-url URL           Release manifest URL (default: the malibu.tech one).
  --allow-unlisted-compose-hash
                               EMERGENCY ONLY (switch, roll, rollback, deploy-prod):
                               go on although the target is not listed or the
                               manifest cannot be verified (switch), or without any
                               check (roll, rollback, deploy-prod without
                               --standby-url). Pinned apps refuse to chat until the
                               serving compose_hash is listed. Switch still refuses a
                               revoked hash, an unverifiable deny list, a missing
                               measurement or a different app identity.
  --malibu-repo PATH           manifest-publish: local MalibuAI/malibu checkout (origin
                               must be github.com/MalibuAI/malibu). Its signing script
                               must match the sha256 pinned in enclave_release_gate.mjs.
                               The measured app_compose is first checked with
                               deploy/tee/verify_app_compose.py --target prod against
                               --to-ref (required).
  --release-key-file PATH      manifest-publish: release-manifest signing key (PEM,
                               mode 600); else MALIBU_RELEASE_SIGNING_KEY_FILE. Only the
                               path is passed on (to the pinned signing script).
  --manifest-publish-timeout SECONDS
                               manifest-publish: wait this long for the site, 0..86400
                               (default 1800)
  --node-bin PATH              Node.js executable for the manifest gate (default: node)
  --lock-file PATH             Override machine-wide gateway deploy lock path
                               (default: $MALIBU_GATEWAY_DEPLOY_LOCK or
                               ${XDG_STATE_HOME:-$HOME/.local/state}/malibu/gateway-deploy.lock)
  --lock-owner OWNER           Override lock owner identifier (default:
                               $MALIBU_GATEWAY_LOCK_OWNER, $ANTIGRAVITY_CONVERSATION_ID,
                               or ${USER:-unknown}@<hostname>)
  --lock-ttl SECONDS           lock-acquire: lease TTL, 60..7200 (default: 1800)
  --lock-reason TEXT           lock-acquire: optional human-readable reason (<= 256 chars)
  --force-break-lock           EMERGENCY ONLY: override another owner's unexpired
                               session lease (prints loud warning to stderr).
                               Mutating modes proceed under flock when no lease
                               exists; on mutating modes --force-break-lock warns
                               and leaves the lease file untouched (use
                               lock-acquire/lock-release to replace or remove it).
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
  python3 -I -B - "$label" "$raw" <<'PY'
import sys, urllib.parse
label, raw = sys.argv[1], sys.argv[2]
if any(ch.isspace() or ord(ch) < 32 or ord(ch) == 127 or ch in ("\\", "{", "}") for ch in raw):
    raise SystemExit(f"{label} must not contain whitespace, control characters, backslashes, or braces")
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

orig_args=("$@")
mode=""
lock_file=""
lock_file_set=false
lock_owner=""
lock_owner_set=false
lock_ttl=""
lock_ttl_set=false
lock_reason=""
lock_reason_set=false
force_break_lock=false
non_lock_flag_set=false
primary_url=""
primary_instance_url=""
standby_url=""
operator_key_file=""
primary_operator_key_file=""
standby_operator_key_file=""
replication_key_file=""
primary_replication_key_file=""
standby_replication_key_file=""
monitor_key_file=""
primary_monitor_key_file=""
standby_monitor_key_file=""
standby_cvm_id=""
prod_cvm_id=""
standby_env=""
prod_env=""
former_primary_standby_env=""
peer_env=""
from_ref=""
to_ref=""
drain_timeout="45"
# The primary hashes its databases in full before it fences (fencePrepareTimeout).
fence_prepare_timeout="120"
skip_full_hash=false
force=false
accept_pending_journal=false
roll_marker=""
roll_marker_ssh=""
roll_marker_ttl="1200"
roll_target=""
standby_exec_cmd=""
phala_bin="phala"
ssh_bin="ssh"
allow_one_way=false
allow_transition_key=false
skip_public_check=false
dry_run=false
target_attestation_url=""
target_phala_cvm_id=""
phala_credentials_file=""
target_attestation_file=""
target_compose_hash=""
target_confinement_hash=""
standby_instance_id=""
manifest_url="https://malibu.tech/.well-known/malibu-enclave-releases.json"
allow_unlisted_compose_hash=false
malibu_repo=""
release_key_file="${MALIBU_RELEASE_SIGNING_KEY_FILE:-}"
manifest_publish_timeout="1800"
node_bin="node"
gh_bin="gh"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode) require_value "$#" "$1"; mode="$2"; shift 2 ;;
    --lock-file) require_value "$#" "$1"; lock_file="$2"; lock_file_set=true; shift 2 ;;
    --lock-owner) require_value "$#" "$1"; lock_owner="$2"; lock_owner_set=true; shift 2 ;;
    --lock-ttl) require_value "$#" "$1"; lock_ttl="$2"; lock_ttl_set=true; shift 2 ;;
    --lock-reason) require_value "$#" "$1"; lock_reason="$2"; lock_reason_set=true; shift 2 ;;
    --force-break-lock) force_break_lock=true; shift ;;
    --primary-url) require_value "$#" "$1"; primary_url="${2%/}"; non_lock_flag_set=true; shift 2 ;;
    --primary-instance-url) require_value "$#" "$1"; primary_instance_url="${2%/}"; non_lock_flag_set=true; shift 2 ;;
    --standby-url) require_value "$#" "$1"; standby_url="${2%/}"; non_lock_flag_set=true; shift 2 ;;
    --operator-key-file) require_value "$#" "$1"; operator_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --primary-operator-key-file) require_value "$#" "$1"; primary_operator_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --standby-operator-key-file) require_value "$#" "$1"; standby_operator_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --replication-key-file) require_value "$#" "$1"; replication_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --primary-replication-key-file) require_value "$#" "$1"; primary_replication_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --standby-replication-key-file) require_value "$#" "$1"; standby_replication_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --monitor-key-file) require_value "$#" "$1"; monitor_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --primary-monitor-key-file) require_value "$#" "$1"; primary_monitor_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --standby-monitor-key-file) require_value "$#" "$1"; standby_monitor_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --standby-cvm-id) require_value "$#" "$1"; standby_cvm_id="$2"; non_lock_flag_set=true; shift 2 ;;
    --prod-cvm-id) require_value "$#" "$1"; prod_cvm_id="$2"; non_lock_flag_set=true; shift 2 ;;
    --standby-env) require_value "$#" "$1"; standby_env="$2"; non_lock_flag_set=true; shift 2 ;;
    --prod-env) require_value "$#" "$1"; prod_env="$2"; non_lock_flag_set=true; shift 2 ;;
    --former-primary-standby-env) require_value "$#" "$1"; former_primary_standby_env="$2"; non_lock_flag_set=true; shift 2 ;;
    --peer-env) require_value "$#" "$1"; peer_env="$2"; non_lock_flag_set=true; shift 2 ;;
    --from-ref) require_value "$#" "$1"; from_ref="$2"; non_lock_flag_set=true; shift 2 ;;
    --to-ref) require_value "$#" "$1"; to_ref="$2"; non_lock_flag_set=true; shift 2 ;;
    --skip-full-hash) skip_full_hash=true; non_lock_flag_set=true; shift ;;
    --force) force=true; non_lock_flag_set=true; shift ;;
    --accept-pending-journal) accept_pending_journal=true; non_lock_flag_set=true; shift ;;
    --drain-timeout) require_value "$#" "$1"; drain_timeout="$2"; non_lock_flag_set=true; shift 2 ;;
    --roll-marker) require_value "$#" "$1"; roll_marker="$2"; non_lock_flag_set=true; shift 2 ;;
    --roll-marker-ssh) require_value "$#" "$1"; roll_marker_ssh="$2"; non_lock_flag_set=true; shift 2 ;;
    --roll-marker-ttl) require_value "$#" "$1"; roll_marker_ttl="$2"; non_lock_flag_set=true; shift 2 ;;
    --roll-target) require_value "$#" "$1"; roll_target="$2"; non_lock_flag_set=true; shift 2 ;;
    --standby-exec-cmd) require_value "$#" "$1"; standby_exec_cmd="$2"; non_lock_flag_set=true; shift 2 ;;
    --phala-bin) require_value "$#" "$1"; phala_bin="$2"; non_lock_flag_set=true; shift 2 ;;
    --ssh-bin) require_value "$#" "$1"; ssh_bin="$2"; non_lock_flag_set=true; shift 2 ;;
    --allow-one-way-migration) allow_one_way=true; non_lock_flag_set=true; shift ;;
    --allow-transition-key) allow_transition_key=true; non_lock_flag_set=true; shift ;;
    --skip-public-check) skip_public_check=true; non_lock_flag_set=true; shift ;;
    --dry-run) dry_run=true; non_lock_flag_set=true; shift ;;
    --target-attestation-url) require_value "$#" "$1"; target_attestation_url="$2"; non_lock_flag_set=true; shift 2 ;;
    --target-phala-cvm-id) require_value "$#" "$1"; [[ -n "$2" ]] || die "$1 requires a non-empty value"; target_phala_cvm_id="$2"; non_lock_flag_set=true; shift 2 ;;
    --phala-credentials-file) require_value "$#" "$1"; [[ -n "$2" ]] || die "$1 requires a non-empty value"; phala_credentials_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --target-attestation-file) require_value "$#" "$1"; target_attestation_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --target-compose-hash) require_value "$#" "$1"; target_compose_hash="$2"; non_lock_flag_set=true; shift 2 ;;
    --target-confinement-hash) require_value "$#" "$1"; target_confinement_hash="$2"; non_lock_flag_set=true; shift 2 ;;
    --standby-instance-id) require_value "$#" "$1"; standby_instance_id="$2"; non_lock_flag_set=true; shift 2 ;;
    --manifest-url) require_value "$#" "$1"; manifest_url="$2"; non_lock_flag_set=true; shift 2 ;;
    --allow-unlisted-compose-hash) allow_unlisted_compose_hash=true; non_lock_flag_set=true; shift ;;
    --malibu-repo) require_value "$#" "$1"; malibu_repo="$2"; non_lock_flag_set=true; shift 2 ;;
    --release-key-file) require_value "$#" "$1"; release_key_file="$2"; non_lock_flag_set=true; shift 2 ;;
    --manifest-publish-timeout) require_value "$#" "$1"; manifest_publish_timeout="$2"; non_lock_flag_set=true; shift 2 ;;
    --node-bin) require_value "$#" "$1"; node_bin="$2"; non_lock_flag_set=true; shift 2 ;;
    --gh-bin) require_value "$#" "$1"; gh_bin="$2"; non_lock_flag_set=true; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) usage; die "unknown argument: $1" ;;
  esac
done

case "$mode" in
  preflight|fence|unfence|deploy-standby|deploy-prod|demote-primary|switch|roll|rollback|manifest-check|manifest-publish|lock-acquire|lock-release|lock-status) ;;
  *) usage; die "--mode must be preflight, fence, unfence, deploy-standby, deploy-prod, demote-primary, switch, roll, rollback, manifest-check, manifest-publish, lock-acquire, lock-release, or lock-status" ;;
esac

script_dir="$(python3 -I -B -c 'import os,sys; print(os.path.dirname(os.path.realpath(sys.argv[1])))' "${BASH_SOURCE[0]}" 2>/dev/null || (cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P))"
scrub_secret_env=(-u GATEWAY_OPERATOR_KEY -u GATEWAY_REPLICATION_KEY -u GATEWAY_ADMIN_READ_KEY -u GATEWAY_ADMIN_KEY -u COORDINATOR_OPERATOR_KEY -u PHALA_CLOUD_API_KEY)
scrub_env_base=(-u GATEWAY_OPERATOR_KEY -u GATEWAY_REPLICATION_KEY -u GATEWAY_ADMIN_READ_KEY -u GATEWAY_ADMIN_KEY -u COORDINATOR_OPERATOR_KEY -u _MALIBU_LOCK_NONCE)
scrub_env=("${scrub_env_base[@]}" -u PHALA_CLOUD_API_KEY)
scrub_node_env=(-u NODE_OPTIONS -u NODE_TLS_REJECT_UNAUTHORIZED -u NODE_USE_ENV_PROXY -u NODE_EXTRA_CA_CERTS -u HTTP_PROXY -u HTTPS_PROXY -u ALL_PROXY -u http_proxy -u https_proxy -u all_proxy)

# --- gateway deploy lock option validation & lock modes ---------------------
if [[ "$lock_file_set" == "true" && -z "$lock_file" ]]; then
  die "--lock-file requires a non-empty value"
fi
if [[ "$lock_owner_set" == "true" && -z "$lock_owner" ]]; then
  die "--lock-owner requires a non-empty value"
fi
if [[ "$lock_ttl_set" == "true" && -z "$lock_ttl" ]]; then
  die "--lock-ttl requires a non-empty value"
fi
if [[ "$lock_ttl_set" == "true" && "$mode" != "lock-acquire" ]]; then
  die "--lock-ttl is used only with --mode lock-acquire"
fi
if [[ "$lock_reason_set" == "true" && "$mode" != "lock-acquire" ]]; then
  die "--lock-reason is used only with --mode lock-acquire"
fi
is_mutating_mode=false
case "$mode" in
  fence|unfence|deploy-standby|deploy-prod|demote-primary|switch|roll|rollback) is_mutating_mode=true ;;
esac
if [[ "$force_break_lock" == "true" && "$mode" != "lock-acquire" && "$mode" != "lock-release" && "$is_mutating_mode" != "true" ]]; then
  die "--force-break-lock is used only with lock-acquire, lock-release, or mutating modes"
fi
case "$mode" in
  lock-acquire|lock-release|lock-status)
    if [[ "$non_lock_flag_set" == "true" ]]; then
      die "--mode $mode does not accept gateway/deploy/manifest/dry-run flags"
    fi
    lock_subcmd="${mode#lock-}"
    lock_cmd_args=()
    if [[ "$lock_file_set" == "true" ]]; then
      lock_cmd_args+=("--lock-file=$lock_file")
    fi
    if [[ "$mode" != "lock-status" && "$lock_owner_set" == "true" ]]; then
      lock_cmd_args+=("--owner=$lock_owner")
    elif [[ "$mode" == "lock-status" && "$lock_owner_set" == "true" ]]; then
      die "--lock-owner is not used with --mode lock-status"
    fi
    if [[ "$mode" == "lock-acquire" ]]; then
      if [[ "$lock_ttl_set" == "true" ]]; then
        lock_cmd_args+=("--ttl=$lock_ttl")
      fi
      if [[ "$lock_reason_set" == "true" ]]; then
        lock_cmd_args+=("--reason=$lock_reason")
      fi
    fi
    if [[ "$force_break_lock" == "true" ]]; then
      lock_cmd_args+=("--force-break-lock")
    fi
    # scrub_env strips _MALIBU_LOCK_NONCE and all secret env vars; lock-*
    # subcommands always acquire LOCK_EX | LOCK_NB and ignore any caller nonce.
    exec env "${scrub_env[@]}" python3 -I -B "$script_dir/gateway_deploy_lock.py" "$lock_subcmd" ${lock_cmd_args[@]+"${lock_cmd_args[@]}"}
    ;;
esac

# --- enclave release manifest gate options ----------------------------------
[[ -z "$standby_instance_id" || "$standby_instance_id" =~ ^[0-9a-fA-F]{16,128}$ ]] || die "--standby-instance-id must be hex"
standby_instance_id="$(printf '%s' "$standby_instance_id" | tr '[:upper:]' '[:lower:]')"
# The CVM that will serve after a switch (and that deploy-prod and
# manifest-publish measure) is the one behind --standby-url. A Phala instance
# origin's first label is <instance-id>-<port>: take the instance id from it,
# and its guest agent (port 8090) as the default measurement source.
expect_instance_id="$standby_instance_id"
derived_target_url=""
if [[ -n "$standby_url" ]]; then
  standby_host="${standby_url#*://}"
  standby_host="${standby_host%%/*}"
  standby_host="${standby_host%%:*}"
  standby_host="$(printf '%s' "$standby_host" | tr 'A-Z' 'a-z')"
  standby_label="${standby_host%%.*}"
  if [[ "$standby_label" =~ ^([0-9a-f]{40})-8080s?$ && "$standby_host" == *.* ]]; then
    if [[ -n "$expect_instance_id" && "$expect_instance_id" != "${BASH_REMATCH[1]}" ]]; then
      die "--standby-instance-id differs from the instance id in --standby-url (${BASH_REMATCH[1]}); refusing to measure one CVM and act on another"
    fi
    expect_instance_id="${BASH_REMATCH[1]}"
    derived_target_url="https://${BASH_REMATCH[1]}-8090.${standby_host#*.}/prpc/Worker.Info"
  fi
fi
if [[ -n "$target_phala_cvm_id" ]]; then
  [[ "$target_phala_cvm_id" =~ ^([0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$ ]] \
    || die "--target-phala-cvm-id must be a UUID (32 hex digits, with or without hyphens)"
  target_phala_cvm_id="$(printf '%s' "$target_phala_cvm_id" | tr -d '-' | LC_ALL=C tr '[:upper:]' '[:lower:]')"
fi
target_sources=0
[[ -z "$target_attestation_url" ]] || target_sources=$((target_sources + 1))
[[ -z "$target_phala_cvm_id" ]] || target_sources=$((target_sources + 1))
[[ -z "$target_attestation_file" ]] || target_sources=$((target_sources + 1))
[[ -z "$target_compose_hash" ]] || target_sources=$((target_sources + 1))
if [[ "$target_sources" -gt 1 ]]; then
  die "give only one of --target-attestation-url, --target-phala-cvm-id, --target-attestation-file, --target-compose-hash"
fi
if [[ -n "$phala_credentials_file" && -z "$target_phala_cvm_id" ]]; then
  die "--phala-credentials-file goes with --target-phala-cvm-id"
fi
if [[ -n "$target_confinement_hash" && -z "$target_compose_hash" ]]; then
  die "--target-confinement-hash goes with --target-compose-hash"
fi
for hv in "$target_compose_hash" "$target_confinement_hash"; do
  [[ -z "$hv" || "$hv" =~ ^[0-9a-fA-F]{64}$ ]] || die "--target-compose-hash / --target-confinement-hash must be 64 hex"
done
case "$mode" in
  switch|manifest-publish|deploy-prod)
    if [[ "$target_sources" -eq 0 && -n "$derived_target_url" ]]; then
      target_attestation_url="$derived_target_url"
      target_sources=1
    fi
    ;;
esac
if [[ "$target_sources" -gt 0 || -n "$standby_instance_id" || -n "$phala_credentials_file" ]]; then
  case "$mode" in
    preflight|deploy-prod|switch|manifest-check|manifest-publish) ;;
    *) die "the --target-*, --phala-credentials-file and --standby-instance-id options are used only with --mode preflight, deploy-prod, switch, manifest-check or manifest-publish" ;;
  esac
fi
if [[ "$allow_unlisted_compose_hash" == "true" ]]; then
  case "$mode" in
    switch|roll|rollback|deploy-prod) ;;
    *) die "--allow-unlisted-compose-hash is used only with --mode switch, roll, rollback or deploy-prod" ;;
  esac
fi
case "$mode" in
  switch|manifest-publish)
    [[ -z "$target_compose_hash" ]] || die "--mode $mode measures the target: give --target-attestation-url, --target-phala-cvm-id or --target-attestation-file (the standby's guest agent Worker.Info or Phala Cloud CVM attestation), not --target-compose-hash"
    if [[ "$mode" == "switch" && -n "$target_attestation_file" ]]; then
      die "--mode switch measures the standby live: a saved --target-attestation-file may predate a redeploy; give --target-attestation-url, --target-phala-cvm-id or a --standby-url to derive it from"
    fi
    if [[ "$mode" == "switch" && -n "$derived_target_url" && -n "$target_attestation_url" && "$target_attestation_url" != "$derived_target_url" ]]; then
      die "--mode switch measures the standby's own guest agent ($derived_target_url); do not give another --target-attestation-url"
    fi
    if [[ "$target_sources" -gt 0 && -z "$expect_instance_id" ]]; then
      die "--mode $mode needs the standby's dstack instance id to tie the measurement to the CVM that will serve: give --standby-instance-id (the first label of --standby-url is not <instance-id>-8080)"
    fi
    ;;
  deploy-prod)
    [[ -z "$target_compose_hash$target_attestation_file" ]] || die "--mode deploy-prod measures the deployed CVM after the deploy: give --target-attestation-url or --target-phala-cvm-id (or a --standby-url it can be derived from)"
    if [[ ( -n "$target_attestation_url" || -n "$target_phala_cvm_id" ) && -z "$expect_instance_id" ]]; then
      die "--mode deploy-prod needs --standby-instance-id with --target-attestation-url or --target-phala-cvm-id"
    fi
    if [[ -n "$target_phala_cvm_id" && "$prod_cvm_id" =~ ^([0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$ ]]; then
      prod_cvm_norm="$(printf '%s' "$prod_cvm_id" | tr -d '-' | LC_ALL=C tr '[:upper:]' '[:lower:]')"
      if [[ "$prod_cvm_norm" != "$target_phala_cvm_id" ]]; then
        die "--target-phala-cvm-id ($target_phala_cvm_id) differs from --prod-cvm-id ($prod_cvm_id); refusing to deploy one CVM and measure another"
      fi
    fi
    ;;
esac
if [[ "$mode" == "manifest-check" && "$target_sources" -ne 1 ]]; then
  die "--mode manifest-check needs --target-attestation-url, --target-phala-cvm-id, --target-attestation-file or --target-compose-hash"
fi
if [[ "$mode" == "manifest-publish" ]]; then
  [[ "$target_sources" -eq 1 ]] || die "--mode manifest-publish needs --target-attestation-url, --target-phala-cvm-id or --target-attestation-file (or a --standby-url to derive it from)"
  [[ -n "$to_ref" ]] || die "--mode manifest-publish needs --to-ref (the reviewed commit deployed on the target)"
  [[ -n "$malibu_repo" ]] || die "--mode manifest-publish needs --malibu-repo (a local MalibuAI/malibu checkout)"
  [[ -d "$malibu_repo" ]] || die "--malibu-repo must be a directory"
  [[ -n "$release_key_file" ]] || die "--mode manifest-publish needs --release-key-file or MALIBU_RELEASE_SIGNING_KEY_FILE"
  [[ -f "$release_key_file" && ! -L "$release_key_file" ]] || die "the release signing key file must be a regular non-symlink file"
fi
if [[ ! "$manifest_publish_timeout" =~ ^[0-9]{1,5}$ ]] || [ "$manifest_publish_timeout" -gt 86400 ]; then
  die "--manifest-publish-timeout must be an integer between 0 and 86400"
fi
for _bin_flag in "--node-bin:$node_bin" "--gh-bin:$gh_bin"; do
  refuse_destructive_cmd "${_bin_flag%%:*}" "${_bin_flag#*:}"
done

if [[ -n "$phala_bin" ]]; then
  refuse_destructive_cmd "--phala-bin" "$phala_bin"
fi
if [[ -n "$ssh_bin" ]]; then
  refuse_destructive_cmd "--ssh-bin" "$ssh_bin"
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
if [[ -n "$primary_instance_url" ]]; then
  validate_origin_url "--primary-instance-url" "$primary_instance_url"
fi
if [[ -n "$standby_url" ]]; then
  validate_origin_url "--standby-url" "$standby_url"
fi
if [[ "$mode" == "rollback" && "$allow_one_way" == "true" ]]; then
  die "--allow-one-way-migration is not allowed with --mode rollback (restore a pre-upgrade -export-db backup instead)"
fi
# Control calls (fence, unfence, demote-reset) are served on the instance
# origin only; the public origin answers 404 for them. Refuse before anything
# is deployed or fenced.
require_primary_instance_url() {
  local what="$1"
  if [[ -z "$primary_instance_url" ]]; then
    if [[ -n "$primary_url" ]]; then
      die "$what needs --primary-instance-url (the primary's :8080 instance origin): --primary-url is the public origin, which serves only GET /healthz and GET /admin/replication/status"
    fi
    die "--primary-instance-url is required for $what"
  fi
  [[ -n "$primary_url" ]] || return 0
  python3 -I -B - "$primary_url" "$primary_instance_url" "$what" <<'PY'
import sys, urllib.parse
def canon(raw):
    p = urllib.parse.urlsplit(raw)
    port = p.port
    if port is None:
        port = 443 if p.scheme == "https" else 80
    return (p.scheme.lower(), (p.hostname or "").lower().rstrip("."), port)
if canon(sys.argv[1]) == canon(sys.argv[2]):
    raise SystemExit(f"[gateway-roll] ERROR: {sys.argv[3]} needs --primary-instance-url to be the instance origin, not the public origin given as --primary-url")
PY
}
case "$mode" in
  fence|unfence|demote-primary|switch|roll|rollback) require_primary_instance_url "--mode $mode" ;;
esac
if [[ -n "$roll_marker" && "$roll_marker" == -* ]]; then
  die "--roll-marker must not start with '-'"
fi
if [[ -n "$roll_marker_ssh" ]]; then
  if [[ "$roll_marker_ssh" == -* || ! "$roll_marker_ssh" =~ ^[A-Za-z0-9._@-]{1,128}$ ]]; then
    die "--roll-marker-ssh has invalid characters"
  fi
  [[ -n "$roll_marker" ]] || die "--roll-marker is required when --roll-marker-ssh is set"
  if [[ ! "$roll_marker" =~ ^/[A-Za-z0-9._/-]+$ || "$roll_marker" == *".."* ]]; then
    die "--roll-marker must be a clean absolute path without '..' when --roll-marker-ssh is set"
  fi
fi

# --- operator keys ----------------------------------------------------------
# Every key is read and checked here, once, in the main shell, so a bad key
# source stops the script before any request, deploy or fence.

read_key_file() {
  local flag="$1"
  local path="$2"
  local min_bytes="$3"
  [[ -f "$path" && ! -L "$path" && -r "$path" ]] || \
    die "$flag must be a readable regular non-symlink file"
  python3 -I -B - "$flag" "$path" "$min_bytes" <<'PY'
import os, stat, sys
flag, path, min_bytes = sys.argv[1], sys.argv[2], int(sys.argv[3])
fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode):
        raise SystemExit(f"[gateway-roll] ERROR: {flag} must be a regular file")
    with os.fdopen(fd, "r", encoding="utf-8") as f:
        raw = f.read()
except SystemExit:
    raise
except Exception as e:
    raise SystemExit(f"[gateway-roll] ERROR: cannot read {flag}: {type(e).__name__}")
if raw.endswith("\r\n"):
    raw = raw[:-2]
elif raw.endswith("\n"):
    raw = raw[:-1]
if not raw:
    raise SystemExit(f"[gateway-roll] ERROR: {flag}: the key file is empty")
if any(ch.isspace() or ord(ch) < 32 or ord(ch) == 127 or ch in ('"', "\\") for ch in raw):
    raise SystemExit(f"[gateway-roll] ERROR: {flag}: key contains disallowed whitespace, control, quote, or backslash characters")
if len(raw.encode("utf-8")) < min_bytes:
    raise SystemExit(f"[gateway-roll] ERROR: {flag}: key is shorter than {min_bytes} bytes")
sys.stdout.write(raw)
PY
}

# load_key VAR FLAG PATH MIN_BYTES: sets VAR to the key in PATH, or leaves it
# empty when PATH is empty. Call it only as a plain top-level command.
load_key() {
  [[ -n "$3" ]] || return 0
  local loaded
  loaded="$(read_key_file "$2" "$3" "$4")" || exit 1
  printf -v "$1" '%s' "$loaded"
}

load_key_env() {
  local var="$1"
  local name="$2"
  local val="${!name:-}"
  [[ -n "$val" ]] || return 0
  if [[ "$val" =~ [[:space:][:cntrl:]] || "$val" == *'"'* || "$val" == *'\'* ]]; then
    die "$name contains disallowed whitespace, control, quote, or backslash characters"
  fi
  [[ "${#val}" -ge "$scoped_key_min_bytes" ]] || die "$name is shorter than $scoped_key_min_bytes bytes"
  printf -v "$var" '%s' "$val"
}

scoped_key_min_bytes=32
[[ -z "$operator_key_file" ]] || die "--operator-key-file is no longer read: give the scoped keys (--replication-key-file, --monitor-key-file); for an instance that still takes one key on every route, give --primary-operator-key-file / --standby-operator-key-file together with --allow-transition-key"
if [[ -n "$primary_operator_key_file$standby_operator_key_file" && "$allow_transition_key" != "true" ]]; then
  die "--primary-operator-key-file / --standby-operator-key-file are used only with --allow-transition-key"
fi
if [[ "$allow_transition_key" == "true" && -z "$primary_operator_key_file$standby_operator_key_file" ]]; then
  die "--allow-transition-key needs --primary-operator-key-file or --standby-operator-key-file"
fi
if [[ "$mode" == "switch" && "$allow_transition_key" == "true" ]]; then
  die "--mode switch does not take --allow-transition-key: while it waits for the public origin, a call may reach either gateway"
fi
if [[ "$force" == "true" && "$mode" != "unfence" && "$mode" != "demote-primary" ]]; then
  die "--force is used only with --mode unfence or demote-primary"
fi
if [[ "$accept_pending_journal" == "true" && "$mode" != "demote-primary" ]]; then
  die "--accept-pending-journal is used only with --mode demote-primary"
fi
if [[ -n "${GATEWAY_OPERATOR_KEY:-}" ]]; then
  printf '[gateway-roll] note: GATEWAY_OPERATOR_KEY is set and is not read by this script\n' >&2
fi

key_generic_replication=""
key_generic_monitor=""
key_replication_primary=""
key_replication_standby=""
key_monitor_primary=""
key_monitor_standby=""
key_transition_primary=""
key_transition_standby=""
load_key_env key_generic_replication GATEWAY_REPLICATION_KEY
load_key_env key_generic_monitor GATEWAY_ADMIN_READ_KEY
load_key key_generic_replication --replication-key-file "$replication_key_file" "$scoped_key_min_bytes"
load_key key_generic_monitor --monitor-key-file "$monitor_key_file" "$scoped_key_min_bytes"
key_replication_primary="$key_generic_replication"
key_replication_standby="$key_generic_replication"
key_monitor_primary="$key_generic_monitor"
key_monitor_standby="$key_generic_monitor"
load_key key_replication_primary --primary-replication-key-file "$primary_replication_key_file" "$scoped_key_min_bytes"
load_key key_replication_standby --standby-replication-key-file "$standby_replication_key_file" "$scoped_key_min_bytes"
load_key key_monitor_primary --primary-monitor-key-file "$primary_monitor_key_file" "$scoped_key_min_bytes"
load_key key_monitor_standby --standby-monitor-key-file "$standby_monitor_key_file" "$scoped_key_min_bytes"
# The transition key is whatever the instance already holds, so only its
# form is checked, not its length.
load_key key_transition_primary --primary-operator-key-file "$primary_operator_key_file" 1
load_key key_transition_standby --standby-operator-key-file "$standby_operator_key_file" 1
# Child processes never need these.
phala_cloud_api_key="${PHALA_CLOUD_API_KEY:-}"

# call_keys SCOPE TARGET prints "class key" lines, in the order they are
# tried: the key of the call's own class for that target, then the target's
# transition key when --allow-transition-key was given. A status read uses
# the target's replication key only when no monitor key was given for it.
# Nothing else is ever sent: no key of a stronger class, no key of the other
# target.
call_keys() {
  local scope="$1"
  local target="$2"
  local var="key_${scope}_${target}"
  local own="${!var}"
  local class="$scope"
  if [[ -z "$own" && "$scope" == "monitor" ]]; then
    var="key_replication_${target}"
    own="${!var}"
    class="replication"
  fi
  if [[ -n "$own" ]]; then
    printf '%s %s\n' "$class" "$own"
  fi
  var="key_transition_${target}"
  local transition="${!var}"
  if [[ "$allow_transition_key" == "true" && -n "$transition" && "$transition" != "$own" ]]; then
    printf 'transition %s\n' "$transition"
  fi
}

# require_key SCOPE TARGET stops the script when a call of that scope to that
# target would have no key. Call it at top level, before the first request.
require_key() {
  local scope="$1"
  local target="$2"
  [[ -z "$(call_keys "$scope" "$target")" ]] || return 0
  if [[ "$scope" == "replication" ]]; then
    die "no key for control calls on the $target: give --${target}-replication-key-file, --replication-key-file or GATEWAY_REPLICATION_KEY"
  fi
  die "no key for status reads on the $target: give --${target}-monitor-key-file, --monitor-key-file or GATEWAY_ADMIN_READ_KEY, or a replication key for the $target"
}

case "$mode" in
  fence|unfence)
    [[ "$dry_run" == "true" ]] || require_key replication primary
    ;;
  demote-primary)
    require_key monitor primary
    [[ "$dry_run" == "true" ]] || require_key replication primary
    ;;
  switch)
    [[ -n "$primary_url" ]] || die "--primary-url is required for --mode switch"
    [[ -n "$standby_url" ]] || die "--standby-url is required for --mode switch"
    if [[ "$dry_run" != "true" ]]; then
      require_key monitor primary
      require_key replication primary
      require_key monitor standby
      require_key replication standby
    fi
    ;;
  deploy-prod)
    if [[ "$dry_run" != "true" && -n "$standby_url" ]]; then
      require_key monitor standby
    fi
    ;;
  roll|rollback)
    if [[ "$dry_run" != "true" ]]; then
      require_key monitor primary
      require_key replication primary
      require_key monitor standby
      if [[ -n "$standby_url" ]]; then
        require_key replication standby
      fi
    fi
    ;;
esac

# --- machine-wide deploy lock (mutating non-dry-run modes only) -------------
# Must run after flag/URL/key validation and BEFORE unsetting caller key env
# vars, creating tmp_root, or making any network call/mutation.
# Threat model: advisory single-UID protection; _MALIBU_LOCK_NONCE is only
# accepted when verify confirms an active LOCK_EX holder, matching nonce, and
# matching wrapper_pid/child_pid PPID.
malibu_lock_wrapper_pid=""
in_switch_cleanup=false
require_lock_wrapper_alive() {
  # Checks live PPID before each mutating step so a SIGKILLed wrapper stops
  # the child before the next mutation (an already-in-flight HTTP/CLI call may
  # still finish; timeouts must signal the full process group). Theoretical
  # limitation: PID reuse matching the dead wrapper's exact PID could pass.
  [[ -n "$malibu_lock_wrapper_pid" && "$in_switch_cleanup" != "true" ]] || return 0
  local live_ppid=""
  live_ppid="$(ps -o ppid= -p "$$" 2>/dev/null | tr -d '[:space:]')" || true
  if [[ -z "$live_ppid" && -r "/proc/$$/status" ]]; then
    live_ppid="$(awk '/^PPid:/{print $2; exit}' "/proc/$$/status" 2>/dev/null | tr -d '[:space:]')" || true
  fi
  if [[ -z "$live_ppid" ]]; then
    die "could not determine live parent PID for gateway deploy lock wrapper check (expected pid $malibu_lock_wrapper_pid); aborting before next mutation"
  fi
  if [[ "$live_ppid" != "$malibu_lock_wrapper_pid" ]]; then
    die "gateway deploy lock wrapper (pid $malibu_lock_wrapper_pid) exited unexpectedly (current ppid=$live_ppid); aborting before next mutation"
  fi
}

if [[ "$is_mutating_mode" == "true" && "$dry_run" != "true" ]]; then
  if [[ -n "${_MALIBU_LOCK_NONCE:-}" ]]; then
    verify_args=()
    if [[ "$lock_file_set" == "true" ]]; then
      verify_args+=("--lock-file=$lock_file")
    fi
    # scrub_secret_env strips all 6 operator/cloud secret env vars while
    # intentionally preserving _MALIBU_LOCK_NONCE for verify (unset right after).
    env "${scrub_secret_env[@]}" python3 -I -B "$script_dir/gateway_deploy_lock.py" verify ${verify_args[@]+"${verify_args[@]}"} || exit 1
    malibu_lock_wrapper_pid="$PPID"
    unset _MALIBU_LOCK_NONCE
  else
    run_lock_args=("--mode=$mode")
    if [[ "$lock_file_set" == "true" ]]; then
      run_lock_args+=("--lock-file=$lock_file")
    fi
    if [[ "$lock_owner_set" == "true" ]]; then
      run_lock_args+=("--owner=$lock_owner")
    fi
    if [[ "$force_break_lock" == "true" ]]; then
      run_lock_args+=("--force-break-lock")
    fi
    # GATEWAY_OPERATOR_KEY, GATEWAY_ADMIN_KEY, and COORDINATOR_OPERATOR_KEY are
    # never read by this script, so unset them before exec. The 3 vars it does
    # read (GATEWAY_REPLICATION_KEY, GATEWAY_ADMIN_READ_KEY, PHALA_CLOUD_API_KEY)
    # are forwarded to the re-exec'd child and scrubbed from the wrapper process
    # environment immediately after Popen() inside gateway_deploy_lock.py.
    unset GATEWAY_OPERATOR_KEY GATEWAY_ADMIN_KEY COORDINATOR_OPERATOR_KEY
    exec python3 -I -B "$script_dir/gateway_deploy_lock.py" run "${run_lock_args[@]}" -- "${BASH:-bash}" -- "$script_dir/gateway-roll.sh" "${orig_args[@]}"
  fi
fi
unset _MALIBU_LOCK_NONCE
unset GATEWAY_OPERATOR_KEY GATEWAY_REPLICATION_KEY GATEWAY_ADMIN_READ_KEY GATEWAY_ADMIN_KEY COORDINATOR_OPERATOR_KEY PHALA_CLOUD_API_KEY

repo_root="$(cd "$script_dir/../.." && pwd -P)"
tee_dir="$repo_root/deploy/tee"

tmp_root="$(mktemp -d)"
chmod 0700 "$tmp_root"
marker_written=false
fenced_this_run=false
promoted_live=false
# --mode switch: "" outside the handoff, "fenced" while a failure is undone
# with an unfence, "promoting" while the outcome of a promote is unknown,
# "promoted" once the standby has the databases.
switch_phase=""

remove_roll_marker() {
  [[ -n "$roll_marker" && "$marker_written" == "true" ]] || return 0
  if [[ -n "$roll_marker_ssh" ]]; then
    local remote_rm_b64
    remote_rm_b64="$(python3 -B -c 'import base64,sys; print(base64.b64encode(sys.stdin.buffer.read()).decode("ascii"))' <<'PY'
import os, stat, sys
path = sys.argv[1]
try:
    st = os.lstat(path)
except FileNotFoundError:
    raise SystemExit(0)
if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
    raise SystemExit(f"refusing to unlink non-regular remote roll marker: {path}")
os.unlink(path)
PY
)"
    if ! env "${scrub_env[@]}" "$ssh_bin" -n -o BatchMode=yes -o ConnectTimeout=10 -- "$roll_marker_ssh" \
      "python3 -I -B -c 'import base64; exec(base64.b64decode(\"${remote_rm_b64}\"))' '${roll_marker}'" </dev/null; then
      printf '[gateway-roll] WARNING: failed to remove remote roll marker %s on %s\n' "$roll_marker" "$roll_marker_ssh" >&2
      return 1
    fi
    marker_written=false
    printf '[gateway-roll] removed remote roll marker %s on %s\n' "$roll_marker" "$roll_marker_ssh"
    return 0
  fi
  if [[ -L "$roll_marker" || ( -e "$roll_marker" && ! -f "$roll_marker" ) ]]; then
    printf '[gateway-roll] WARNING: refusing to unlink non-regular local roll marker %s\n' "$roll_marker" >&2
    return 1
  fi
  rm -f -- "$roll_marker"
  marker_written=false
  printf '[gateway-roll] removed roll marker %s\n' "$roll_marker"
}

cleanup() {
  local rc=$?
  # A closed terminal must not cut the unfence short.
  trap '' INT TERM HUP PIPE
  # Nor may what it could not print: bash 3.2 writes such text into the next
  # redirected file, here the request to unfence.
  if ! ( printf '[gateway-roll] cleaning up\n' ) 2>/dev/null; then
    exec >/dev/null
    printf '\n'
  fi
  if ! ( printf '[gateway-roll] exit code %s\n' "$rc" >&2 ); then
    exec 2>/dev/null
    printf '\n' >&2
  fi
  if [[ -n "$switch_phase" ]]; then
    switch_cleanup || true
  fi
  remove_roll_marker || true
  rm -rf "$tmp_root" || true
  if [[ -n "$switch_phase" ]]; then
    : # switch_cleanup has reported
  elif [[ "$rc" -ne 0 && "$promoted_live" == "true" ]]; then
    printf '[gateway-roll] CRITICAL: standby %s WAS PROMOTED; do NOT unfence former primary. Finish deploying prod to %s and demote/standby %s.\n' "${standby_cvm_id:-<standby>}" "${standby_cvm_id:-<standby>}" "${prod_cvm_id:-<former-primary>}" >&2
  elif [[ "$rc" -ne 0 && "$fenced_this_run" == "true" ]]; then
    printf '[gateway-roll] WARNING: primary remains FENCED. Check promotion state before calling --mode unfence to avoid split-brain.\n' >&2
  fi
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 141' PIPE
trap 'exit 143' TERM

validate_env_file() {
  local compose_file="$1"
  local env_file="$2"
  [[ -n "$env_file" ]] || die "env file path is required for $compose_file"
  [[ -e "$env_file" && ! -L "$env_file" && -f "$env_file" && -r "$env_file" ]] || \
    die "env file must be a readable regular non-symlink file: $env_file"
  env "${scrub_env[@]}" python3 -B "$tee_dir/check_env_file.py" "$compose_file" "$env_file"
}

# Every gateway must carry the same relay buyer reference secret and relay
# bases (SPEC-006-R033 item 13): two values would give one account two
# references. The TEE discards gateway logs, so this is where the operator
# sees the secret's fingerprint; the secret itself is never printed. It runs
# in every mode given two or more env files (--standby-env, --prod-env,
# --former-primary-standby-env, --peer-env).
check_same_relay_ref() {
  local files=()
  [[ -n "$standby_env" ]] && files+=("$standby_env")
  [[ -n "$prod_env" ]] && files+=("$prod_env")
  [[ -n "$former_primary_standby_env" ]] && files+=("$former_primary_standby_env")
  [[ -n "$peer_env" ]] && files+=("$peer_env")
  [[ "${#files[@]}" -ge 2 ]] || return 0
  local f
  for f in "${files[@]}"; do
    [[ -e "$f" && ! -L "$f" && -f "$f" && -r "$f" ]] || die "env file must be a readable regular non-symlink file: $f"
  done
  # The peer env must be another CVM's file, not the deployed one again.
  if [[ -n "$peer_env" ]]; then
    # --peer-env is the last entry of files.
    for f in "${files[@]:0:${#files[@]}-1}"; do
      if [[ "$f" -ef "$peer_env" ]]; then
        die "--peer-env is the same file as another env file given; it must be the other gateway CVM's env file"
      fi
    done
  fi
  env "${scrub_env[@]}" python3 -B "$tee_dir/check_env_file.py" --same-relay-ref "${files[@]}" || \
    die "the gateway env files must carry the same MALIBU_RELAY_BUYER_REF_SECRET and MALIBU_RELAY_BASE_URLS"
}

# deploy-prod and deploy-standby change one CVM's env: when it carries a
# relay buyer reference, the other CVM's env must be given to compare with.
require_peer_env_for_relay_ref() {
  local env_file="$1"
  [[ -z "$peer_env" ]] || return 0
  local rc=0
  env "${scrub_env[@]}" python3 -B "$tee_dir/check_env_file.py" --sets-relay-ref "$env_file" || rc=$?
  case "$rc" in
    0) die "--mode $mode: $env_file sets MALIBU_RELAY_BUYER_REF_SECRET or MALIBU_RELAY_BASE_URLS; give --peer-env (the other gateway CVM's env file) so both are checked to carry the same values" ;;
    1) ;;
    *) die "--mode $mode: $env_file is outside the env-file syntax the TEE tooling accepts" ;;
  esac
}

validate_cvm_id() {
  local label="$1"
  local cid="$2"
  [[ -n "$cid" ]] || die "$label is required"
  [[ "$cid" =~ ^[A-Za-z0-9][A-Za-z0-9-]{5,127}$ ]] || die "$label has invalid characters"
}

# curl_with_auth SCOPE TARGET METHOD URL BODY OUT_FILE [MAX_TIME] [EXTRA_FLAG]
# prints the HTTP status. SCOPE is "replication" or "monitor", TARGET is
# "primary" or "standby". The keys come from call_keys; a 401 means the
# instance did nothing, so the call may be repeated with the transition key
# when that is allowed. Any other status is final.
curl_with_auth() {
  local scope="$1"
  local target="$2"
  local method="$3"
  local url="$4"
  local body="${5:-}"
  local out_file="$6"
  local max_time="${7:-}"
  local extra_flag="${8:-}"
  local keys
  keys="$(call_keys "$scope" "$target")"
  [[ -n "$keys" ]] || die "no key to send on $method $url"
  local cfg="$tmp_root/curl-auth.cfg"
  local -a args=(-q -g -sS -o "$out_file" -w '%{http_code}' -K "$cfg" -X "$method")
  if [[ -n "$extra_flag" ]]; then
    args+=("$extra_flag")
  fi
  if [[ -n "$body" ]]; then
    args+=(-H 'Content-Type: application/json' --data "$body" --max-time "${max_time:-$((drain_timeout + 15))}")
  else
    args+=(--max-time "${max_time:-20}")
  fi
  args+=(--url "$url")
  local code="000"
  local class key
  while IFS=' ' read -r class key <&3; do
    if [[ "$class" == "transition" ]]; then
      printf '[gateway-roll] %s %s: sending the transition key (class: single operator key) to the %s\n' "$method" "$url" "$target" >&2
    fi
    (
      umask 077
      printf 'header = "Authorization: Bearer %s"\n' "$key" > "$cfg"
    )
    code="$(curl "${args[@]}")" || true
    rm -f -- "$cfg"
    [[ -n "$code" ]] || code="000"
    [[ "$code" == "401" ]] || break
  done 3<<< "$keys"
  printf '%s' "$code"
}

write_roll_marker() {
  local target_label="$1"
  [[ -n "$roll_marker" ]] || return 0
  if [[ -n "$roll_marker_ssh" ]]; then
    if [[ "$dry_run" == "true" ]]; then
      printf '[gateway-roll] DRY-RUN write remote roll marker %s on %s (target=%s, mode=%s, ttl=%ss)\n' "$roll_marker" "$roll_marker_ssh" "$target_label" "$mode" "$roll_marker_ttl"
      return 0
    fi
    local payload_file="$tmp_root/roll-marker-payload.json"
    python3 -B - "$target_label" "$mode" "$roll_marker_ttl" > "$payload_file" <<'PY'
import datetime as dt, json, sys
target, mode, ttl = sys.argv[1], sys.argv[2], min(int(sys.argv[3]), 1200)
now = dt.datetime.now(dt.timezone.utc)
payload = {
    "target": target,
    "mode": mode,
    "started_at": now.isoformat(timespec="seconds"),
    "expires_at": (now + dt.timedelta(seconds=ttl)).isoformat(timespec="seconds"),
    "ttl_seconds": ttl,
}
print(json.dumps(payload, indent=2, sort_keys=True))
PY
    local remote_b64
    remote_b64="$(python3 -B -c 'import base64,sys; print(base64.b64encode(sys.stdin.buffer.read()).decode("ascii"))' <<'PY'
import os, stat, sys, tempfile
path = sys.argv[1]
raw = sys.stdin.buffer.read(8193)
if len(raw) > 8192 or not raw.strip():
    raise SystemExit("invalid roll marker payload size")
parent = os.path.dirname(os.path.abspath(path))
if not os.path.isdir(parent):
    raise SystemExit(f"remote roll marker parent directory does not exist: {parent}")
try:
    st = os.lstat(path)
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        raise SystemExit(f"remote roll marker path is not a regular file: {path}")
except FileNotFoundError:
    pass
tmp_path = ""
try:
    with tempfile.NamedTemporaryFile(mode="wb", dir=parent, prefix=".roll-marker.", suffix=".tmp", delete=False) as f:
        tmp_path = f.name
        f.write(raw)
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
)"
    marker_written=true
    if ! (
      cat "$payload_file" | env "${scrub_env[@]}" "$ssh_bin" -o BatchMode=yes -o ConnectTimeout=10 -- "$roll_marker_ssh" \
        "python3 -I -B -c 'import base64; exec(base64.b64decode(\"${remote_b64}\"))' '${roll_marker}'"
    ); then
      # Keep marker_written=true so cleanup attempts an idempotent unlink in
      # case SSH dropped after os.replace succeeded on the remote host.
      die "failed to write remote roll marker $roll_marker on $roll_marker_ssh"
    fi
    printf '[gateway-roll] wrote remote roll marker %s on %s (target=%s, ttl=%ss)\n' "$roll_marker" "$roll_marker_ssh" "$target_label" "$roll_marker_ttl"
    return 0
  fi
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
  env "${scrub_env[@]}" python3 -B "$script_dir/gateway_schema_check.py" \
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
    if [[ ( "$mode" == "roll" || "$mode" == "switch" ) && "$allow_one_way" != "true" ]]; then
      die "$mode refused: non-additive or unknown schema ($cls, rc=$rc); take an -export-db backup and pass --allow-one-way-migration for a planned maintenance window"
    fi
    if [[ "$allow_one_way" == "true" ]]; then
      printf '[gateway-roll] WARNING: proceeding across non-additive schema (%s) under --allow-one-way-migration\n' "$cls" >&2
    fi
  fi
}

# --- enclave release manifest gate ------------------------------------------
# scripts/ops/enclave_release_gate.mjs verifies the signed manifest and deny
# list and measures the target; it needs only Node.js (no packages).

gate_target_args() {
  if [[ -n "$target_attestation_url" ]]; then
    printf '%s\n' --target-url "$target_attestation_url"
  elif [[ -n "$target_phala_cvm_id" ]]; then
    printf '%s\n' --target-phala-cvm-id "$target_phala_cvm_id"
  elif [[ -n "$target_attestation_file" ]]; then
    printf '%s\n' --target-file "$target_attestation_file"
  elif [[ -n "$target_compose_hash" ]]; then
    printf '%s\n' --target-compose-hash "$target_compose_hash"
    if [[ -n "$target_confinement_hash" ]]; then
      printf '%s\n' --target-confinement-hash "$target_confinement_hash"
    else
      printf '%s\n' --confinement-from-compose "$tee_dir/docker-compose.prod.yaml"
    fi
  fi
  if [[ -n "$expect_instance_id" ]]; then
    printf '%s\n' --expect-instance-id "$expect_instance_id"
  fi
}

# Exit codes of enclave_release_gate.mjs: 0 listed, 3 manifest unavailable or
# unverified, 10 not listed, 11 revoked, 13 deny list unavailable or
# unverified, 14 target not measured or not the expected CVM, 15 app/KMS/image
# identity differs (an app update is needed, not a manifest bump).
run_enclave_gate() {
  local sub="$1"
  shift
  command -v "$node_bin" >/dev/null 2>&1 || { printf '[gateway-roll] ERROR: Node.js (%s) is required for the enclave release manifest gate\n' "$node_bin" >&2; return 2; }
  local -a args=("$sub" --manifest-url "$manifest_url" --reference "$repo_root/sdk/reference/malibu-tee-reference.json")
  local line
  while IFS= read -r line; do
    args+=("$line")
  done < <(gate_target_args)
  # Pass --phala-credentials-file directly so paths with newlines cannot split.
  [[ -z "$phala_credentials_file" ]] || args+=(--phala-credentials-file "$phala_credentials_file")
  # Tests only; the helper refuses them unless the manifest URL is loopback.
  [[ -z "${GATEWAY_ROLL_TEST_RELEASE_PUBKEY_HEX:-}" ]] || args+=(--test-release-pubkey-hex "$GATEWAY_ROLL_TEST_RELEASE_PUBKEY_HEX")
  [[ -z "${GATEWAY_ROLL_TEST_DENYLIST_PUBKEY_HEX:-}" ]] || args+=(--test-denylist-pubkey-hex "$GATEWAY_ROLL_TEST_DENYLIST_PUBKEY_HEX")
  [[ -z "${GATEWAY_ROLL_TEST_SIGNER_PINS:-}" ]] || args+=(--test-signer-pins "$GATEWAY_ROLL_TEST_SIGNER_PINS")
  [[ -z "${GATEWAY_ROLL_TEST_APP_COMPOSE_VERIFIER:-}" ]] || args+=(--test-app-compose-verifier "$GATEWAY_ROLL_TEST_APP_COMPOSE_VERIFIER")
  [[ -z "$target_phala_cvm_id" || -z "${GATEWAY_ROLL_TEST_PHALA_API_BASE_URL:-}" ]] || args+=(--test-phala-api-base-url "$GATEWAY_ROLL_TEST_PHALA_API_BASE_URL")
  # Pass PHALA_CLOUD_API_KEY via shell env prefix (envp), never as an env argv argument.
  if [[ -n "$target_phala_cvm_id" && -n "$phala_cloud_api_key" ]]; then
    PHALA_CLOUD_API_KEY="$phala_cloud_api_key" env "${scrub_env_base[@]}" "${scrub_node_env[@]}" "$node_bin" "$script_dir/enclave_release_gate.mjs" "${args[@]}" "$@"
  else
    env "${scrub_env[@]}" "${scrub_node_env[@]}" "$node_bin" "$script_dir/enclave_release_gate.mjs" "${args[@]}" "$@"
  fi
}

print_publish_hint() {
  printf '[gateway-roll] publish the target first (opens a MalibuAI/malibu PR and waits until the site serves it):\n' >&2
  printf '[gateway-roll]   scripts/ops/gateway-roll.sh --mode manifest-publish --standby-url <standby :8080> [--target-phala-cvm-id <cvm-uuid> | --target-attestation-url <its guest agent>/prpc/Worker.Info] --to-ref <deployed commit> --malibu-repo <malibu checkout> --release-key-file <key-path>\n' >&2
}

warn_unlisted_bypass() {
  {
    printf '[gateway-roll] ************************************************************\n'
    printf '[gateway-roll] WARNING: --allow-unlisted-compose-hash: %s\n' "$1"
    printf '[gateway-roll] WARNING: pinned Malibu apps will show "Update Malibu to keep chatting"\n'
    printf '[gateway-roll] WARNING: until the compose_hash that serves is listed. Publish it now.\n'
    printf '[gateway-roll] ************************************************************\n'
  } >&2
  print_publish_hint
}

# enclave_gate CONTEXT: refuses (exit) unless the target is listed. Under
# --allow-unlisted-compose-hash only "not listed" (10) and "manifest
# unavailable or unverified" (3) go on, loudly; a missing measurement, a deny
# list that cannot be verified, a revoked hash or a different app identity
# always refuse.
enclave_gate() {
  local context="$1"
  if [[ "$target_sources" -eq 0 ]]; then
    die "$context needs the target's measurement for the enclave release manifest gate: give --standby-url <instance-id>-8080 origin (its guest agent is measured) or --target-phala-cvm-id / --target-attestation-url / --target-attestation-file with --standby-instance-id"
  fi
  local rc=0
  run_enclave_gate check || rc=$?
  case "$rc" in
    0)
      printf '[gateway-roll] enclave release manifest gate passed for %s\n' "$context"
      return 0
      ;;
    11) die "$context refused: the target compose_hash is revoked in the signed deny list" ;;
    13) die "$context refused: the signed deny list could not be fetched or verified, so revocation is unknown" ;;
    14) die "$context refused: the target could not be measured or is not the expected CVM (use --target-phala-cvm-id or the standby's <instance-id>-8090 guest agent URL, not the shared <app-id>-8090 one)" ;;
    15) die "$context refused: the target's app-id, KMS or dstack image differs from sdk/reference/malibu-tee-reference.json; pinned apps need an app update" ;;
    3|10)
      if [[ "$allow_unlisted_compose_hash" == "true" ]]; then
        warn_unlisted_bypass "$context goes on although the enclave release manifest gate failed (rc=$rc)"
        return 0
      fi
      [[ "$rc" -ne 10 ]] || print_publish_hint
      die "$context refused by the enclave release manifest gate (rc=$rc); --allow-unlisted-compose-hash only in an emergency"
      ;;
    *) die "$context refused: the enclave release manifest gate failed (rc=$rc)" ;;
  esac
}

# After a deploy-prod onto the standby: say whether a switch to it will pass.
# Advisory (the deploy is done); only a revoked hash fails the run.
report_deployed_target() {
  local fatal_revoked="${1:-true}"
  local rc=0 attempt
  for attempt in 1 2 3 4 5 6; do
    rc=0
    run_enclave_gate check || rc=$?
    [[ "$rc" -eq 14 || "$rc" -eq 3 || "$rc" -eq 13 ]] || break
    [[ "$attempt" -lt 6 ]] && sleep 10
  done
  case "$rc" in
    0) printf '[gateway-roll] the deployed CVM runs a listed compose_hash: --mode switch to it will pass the gate\n' ;;
    10)
      printf '[gateway-roll] the deployed CVM runs a compose_hash that is NOT listed yet; do not switch to it before publishing:\n' >&2
      print_publish_hint
      ;;
    11)
      if [[ "$fatal_revoked" == "true" ]]; then
        die "the deployed CVM runs a compose_hash that is REVOKED in the signed deny list; do not switch to it"
      fi
      printf '[gateway-roll] CRITICAL: the deployed CVM runs a compose_hash that is REVOKED in the signed deny list; pinned apps refuse it\n' >&2
      ;;
    2) die "could not run the enclave release manifest check (usage or credentials error, rc=2)" ;;
    15) printf '[gateway-roll] WARNING: the deployed CVM has a different app-id, KMS or dstack image than the reference; pinned apps need an app update before a switch\n' >&2 ;;
    *) printf '[gateway-roll] WARNING: could not check the deployed CVM against the release manifest (rc=%s); run --mode manifest-check before --mode switch\n' "$rc" >&2 ;;
  esac
}

# deploy-prod: the CVM named by --prod-cvm-id must be the instance behind
# --standby-url (its `phala cvms get --json` names that instance id).
require_prod_cvm_is_standby() {
  validate_cvm_id "--prod-cvm-id" "$prod_cvm_id"
  if [[ -z "$expect_instance_id" ]]; then
    if [[ "$allow_unlisted_compose_hash" == "true" ]]; then
      warn_unlisted_bypass "--mode deploy-prod cannot tie --prod-cvm-id to the standby (no instance id)"
      return 0
    fi
    die "--mode deploy-prod needs the standby's instance id to tie --prod-cvm-id to it: give --standby-instance-id (the first label of --standby-url is not <instance-id>-8080)"
  fi
  local info_file="$tmp_root/cvm-info.json" rc=0
  env "${scrub_env[@]}" "$phala_bin" cvms get "$prod_cvm_id" --json > "$info_file" 2>/dev/null || rc=$?
  if [[ "$rc" -eq 0 ]] && python3 -B - "$info_file" "$expect_instance_id" <<'PY'
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        doc = json.load(f)
except Exception:
    raise SystemExit(1)
found = set()
def walk(v):
    if isinstance(v, dict):
        for k, x in v.items():
            if k == "instance_id" and isinstance(x, str):
                found.add(x.lower().removeprefix("0x"))
            walk(x)
    elif isinstance(v, list):
        for x in v:
            walk(x)
walk(doc)
if found == {sys.argv[2]}:
    raise SystemExit(0)
raise SystemExit(2 if found else 1)
PY
  then
    printf '[gateway-roll] --prod-cvm-id %s is instance %s (the standby)\n' "$prod_cvm_id" "$expect_instance_id"
    return 0
  else
    rc=$?
  fi
  if [[ "$rc" -eq 2 ]]; then
    die "--prod-cvm-id $prod_cvm_id is a different instance than the standby $expect_instance_id (phala cvms get --json); refusing to deploy onto a CVM that may serve, even with --allow-unlisted-compose-hash"
  fi
  if [[ "$allow_unlisted_compose_hash" == "true" ]]; then
    warn_unlisted_bypass "--mode deploy-prod could not confirm that --prod-cvm-id is the standby instance $expect_instance_id"
    return 0
  fi
  die "--prod-cvm-id $prod_cvm_id is not confirmed to be the standby instance $expect_instance_id (phala cvms get --json); refusing to deploy onto a CVM that may serve"
}

run_manifest_publish() {
  local commit
  commit="$(git -C "$repo_root" rev-parse --verify --end-of-options "${to_ref}^{commit}")" || die "cannot resolve --to-ref $to_ref"
  printf '[gateway-roll] manifest-publish: malibu_core_commit=%s\n' "$commit"
  local rc=0
  if [[ "$dry_run" == "true" ]]; then
    run_enclave_gate check || rc=$?
    case "$rc" in
      0) printf '[gateway-roll] DRY-RUN the target is already listed; nothing to publish\n' ;;
      10) printf '[gateway-roll] DRY-RUN would verify the app_compose for %s, sign manifest v(N+1), open a MalibuAI/malibu PR and wait up to %ss for the site\n' "$commit" "$manifest_publish_timeout" ;;
      *) die "manifest-publish would refuse (rc=$rc)" ;;
    esac
    return 0
  fi
  MALIBU_RELEASE_SIGNING_KEY_FILE="$release_key_file" run_enclave_gate publish --commit "$commit" --malibu-repo "$malibu_repo" \
    --app-compose-verifier "$tee_dir/verify_app_compose.py" --live-timeout "$manifest_publish_timeout" --gh-bin "$gh_bin" || rc=$?
  [[ "$rc" -eq 0 ]] || die "manifest-publish failed (rc=$rc)"
  printf '[gateway-roll] manifest-publish complete: the live manifest lists the target\n'
}

check_primary_status() {
  local target_url="${1:-$primary_url}"
  local save_gens_to="${2:-}"
  local no_keepalive="${3:-}"
  local key_target="${4:-primary}" # whose keys to send: the CVM that answers at target_url
  [[ -n "$target_url" ]] || die "--primary-url is required"
  local resp_file="$tmp_root/repl-status.json"
  local code
  code="$(curl_with_auth monitor "$key_target" GET "$target_url/admin/replication/status" "" "$resp_file" "" "$no_keepalive")" || die "could not send the request"
  [[ "$code" == "200" ]] || die "GET $target_url/admin/replication/status returned HTTP $code"
  python3 -B - "$resp_file" "$save_gens_to" <<'PY'
import json, sys
path, save_to = sys.argv[1], sys.argv[2]
with open(path, encoding="utf-8") as f:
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
ja = d.get("journal_adoption")
if isinstance(ja, dict):
    state = ja.get("state")
    if state == "pending":
        print(f"[gateway-roll] WARNING: primary journal_adoption is pending (unsealed={ja.get('unsealed')!r}, revalidate_remaining={ja.get('revalidate_remaining')!r}, quarantined={ja.get('quarantined')!r}); a fence, switch or roll is refused until it is done", file=sys.stderr)
    elif state == "blocked":
        print(f"[gateway-roll] WARNING: primary journal_adoption is blocked (reason={ja.get('reason')!r}): a former primary's journal mirror waits for an operator to adopt or discard it", file=sys.stderr)
    if ja.get("held_mirror") is True:
        print("[gateway-roll] WARNING: primary holds a settlement journal mirror kept while it was a standby; adopt or discard it (docs/runbooks/gateway-journal-adoption.md)", file=sys.stderr)
if save_to:
    sources = d.get("sources")
    if not isinstance(sources, dict) or not sources:
        raise SystemExit("primary status did not include non-empty sources map")
    with open(save_to, "w", encoding="utf-8") as out:
        json.dump(sources, out, sort_keys=True)
print("[gateway-roll] primary status OK (role=primary, fenced=false, draining=false)")
PY
}

check_standby_status() {
  local target_url="$1"
  local mode_req="${2:-true}" # "true" (verified DBs + parity), "parity" (parity only), "false" (alive only)
  local key_target="${3:-standby}" # whose keys to try first: "standby" or "primary"
  local resp_file="$tmp_root/standby-status.json"
  local code
  code="$(curl_with_auth monitor "$key_target" GET "$target_url/admin/replication/status" "" "$resp_file")" || die "could not send the request"
  [[ "$code" == "200" ]] || return 1
  python3 -B - "$resp_file" "$mode_req" <<'PY'
import json, sys
path, mode_req = sys.argv[1], sys.argv[2]
with open(path, encoding="utf-8") as f:
    d = json.load(f)
if d.get("ok") is not True or d.get("role") != "standby":
    raise SystemExit(f"unexpected standby status: ok={d.get('ok')!r} role={d.get('role')!r}")
jr = d.get("journal_replica")
if isinstance(jr, dict) and jr.get("held_for_adoption") is True:
    print(f"[gateway-roll] WARNING: standby holds a settlement journal mirror awaiting adoption (held_source_database={jr.get('held_source_database')!r}); while it is held, a live mirror marked for adoption too cannot be set aside and the standby then mirrors nothing (last_error adoption_held) until it is primary and an operator adopts or discards the held one (docs/runbooks/gateway-journal-adoption.md)", file=sys.stderr)
if mode_req == "false":
    print("[gateway-roll] standby alive (role=standby)")
    raise SystemExit(0)
for pk in ("manifest_parity", "serving_parity", "certs_parity"):
    if d.get(pk) is not True:
        raise SystemExit(f"standby {pk}={d.get(pk)!r}")
if mode_req == "parity":
    print("[gateway-roll] standby parity OK (role=standby, manifest/serving/certs parity=true)")
    raise SystemExit(0)
dbs = d.get("databases")
if not isinstance(dbs, dict) or not dbs:
    raise SystemExit("standby databases map empty")
for name, info in dbs.items():
    if not isinstance(info, dict) or info.get("verified") is not True or info.get("stopped") is True:
        raise SystemExit(f"standby db {name} not verified/healthy: {info!r}")
print("[gateway-roll] standby status OK (role=standby, parity=true, all DBs verified)")
PY
}

wait_standby_ready() {
  local target_url="$1"
  local require_verified="${2:-true}"
  local key_target="${3:-standby}"
  local attempt
  for attempt in $(seq 1 36); do
    if check_standby_status "$target_url" "$require_verified" "$key_target" 2>/dev/null; then
      return 0
    fi
    sleep 5
  done
  die "standby at $target_url did not report healthy role=standby ($require_verified) within 180s"
}

do_standby_promote_http() {
  local target_url="$1"
  local dry_flag="$2"
  local resp_file="$tmp_root/standby-promote-${dry_flag}.json"
  local code
  # 330s gives 30s headroom over the gateway's 300s write deadline
  # (pause 30s + sync_final 180s + commit 60s = 270s worst-case server budget).
  if [[ "$dry_flag" == "false" ]]; then
    require_lock_wrapper_alive
    promoted_live=true
  fi
  code="$(curl_with_auth replication standby POST "$target_url/admin/replication/promote" "{\"dry_run\":$dry_flag,\"sync_final\":true}" "$resp_file" 330)" || die "could not send the request"
  if [[ "$code" != "200" ]]; then
    if [[ "$dry_flag" == "false" ]]; then
      if [[ "$code" == "400" || "$code" == "401" || "$code" == "403" || "$code" == "404" || "$code" == "405" ]]; then
        promoted_live=false
      elif [[ "$code" == "000" || "$code" == 5* ]]; then
        printf '[gateway-roll] CRITICAL: live promote returned HTTP %s; standby MAY be partially or fully promoted. Inspect %s/admin/replication/status before any unfence.\n' "$code" "$target_url" >&2
      fi
    fi
    die "POST $target_url/admin/replication/promote (dry_run=$dry_flag) returned HTTP $code: $(head -c 512 "$resp_file" 2>/dev/null || true)"
  fi
  python3 -B - "$resp_file" "$dry_flag" <<'PY'
import json, sys
path, is_dry = sys.argv[1], sys.argv[2] == "true"
with open(path, encoding="utf-8") as f:
    d = json.load(f)
if d.get("ok") is not True:
    raise SystemExit(f"promote ok != true: {d!r}")
if not is_dry and d.get("promoted") is not True:
    raise SystemExit(f"promote promoted != true: {d!r}")
print(f"[gateway-roll] standby promote (dry_run={str(is_dry).lower()}) OK")
PY
  if [[ "$dry_flag" == "false" ]]; then
    promoted_live=true
  fi
}

# A demote-reset waits for answers that still run on the old primary: up to
# 62 minutes, and then up to 15 for what they left to settle.
demote_wait_limit=4800

# wait_demote_reset URL waits while a demote-reset runs there. demote_state is
# the state afterwards; the gateway restarts right after a reset.
wait_demote_reset() {
  local target_url="$1"
  local seen=false reported=-60
  local until=$((SECONDS + 150))
  local limit=$((SECONDS + demote_wait_limit))
  while :; do
    demote_state="$(switch_status primary "$target_url")"
    if [[ "$demote_state" == "resetting" ]]; then
      seen=true
      until=$((SECONDS + 150))
      if (( SECONDS - reported >= 30 )); then
        reported="$SECONDS"
        python3 -B - "$tmp_root/switch-status-primary.json" <<'PY' || true
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
hold = d.get("hold") if isinstance(d.get("hold"), dict) else {}
print(f"[gateway-roll] the old primary still runs {int(d.get('running_answers') or 0)} answers of its own and forwards {int(hold.get('forwards') or 0)}")
PY
      fi
    elif [[ "$demote_state" == "settling" ]]; then # it crashed; seconds, normally
      seen=true
    elif [[ "$demote_state" != "none" || "$seen" == "false" ]]; then
      break
    fi
    (( SECONDS < until && SECONDS < limit )) || break
    sleep 1
  done
}

wait_demote_done() {
  local demote_state=none
  wait_demote_reset "$1"
  if [[ "$demote_state" == "none" ]]; then # one unanswered read, or a restart
    sleep 5
    wait_demote_reset "$1"
  fi
  [[ "$demote_state" == "standby" ]] || die "the demote-reset did not finish: $1 reports '$demote_state' (see 'Switch roles' in deploy/tee/README.md)"
  printf '[gateway-roll] former primary demote-reset OK; it follows\n'
}

do_demote_primary() {
  require_lock_wrapper_alive
  local target_url="$1"
  local expected_gens_file="$2"
  local body_file="$tmp_root/demote-body.json"
  local resp_file="$tmp_root/demote-resp.json"
  python3 -B - "$expected_gens_file" "$body_file" "$accept_pending_journal" "$force" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    gens = json.load(f)
if not isinstance(gens, dict) or not gens:
    raise SystemExit("expected_generations must be a non-empty object")
with open(sys.argv[2], "w", encoding="utf-8") as out:
    body = {"confirm": "reset-fenced-primary", "expected_generations": gens}
    if sys.argv[3] == "true":
        body["accept_pending_journal"] = True
    if sys.argv[4] == "true":
        body["force"] = True
    json.dump(body, out)
PY
  local body
  body="$(cat "$body_file")"
  local code
  code="$(curl_with_auth replication primary POST "$target_url/admin/replication/demote-reset" "$body" "$resp_file" 150)" || die "could not send the request"
  if [[ "$code" == "202" ]]; then
    printf '[gateway-roll] the old primary finishes its running answers before it resets; the new primary already serves\n'
    wait_demote_done "$target_url"
    return 0
  fi
  if [[ "$code" != "200" ]]; then
    die "POST $target_url/admin/replication/demote-reset returned HTTP $code: $(head -c 512 "$resp_file" 2>/dev/null || true)"
  fi
  python3 -B - "$resp_file" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
if d.get("ok") is not True or d.get("demoted") is not True:
    raise SystemExit(f"demote-reset unexpected response: {d!r}")
print(f"[gateway-roll] former primary demote-reset OK (removed_files={len(d.get('removed_files') or [])})")
PY
}

verify_promoted_primary_gens() {
  local target_url="$1"
  local prev_gens_file="$2"
  local out_gens_file="$3"
  local attempt hz_code
  # attempts=1 for a caller that has its own loop; allow_missing_db=true to
  # warn, not fail, about a database other than the main one.
  local tries="${attempts:-24}"
  for attempt in $(seq 1 "$tries"); do
    hz_code="$(curl -q -sS --no-keepalive -o /dev/null -w '%{http_code}' --max-time 15 "$target_url/healthz" || true)"
    [[ -n "$hz_code" ]] || hz_code="000"
    if [[ "$hz_code" == "200" ]]; then
      local resp_file="$tmp_root/promoted-status.json"
      local st_code
      st_code="$(curl_with_auth monitor standby GET "$target_url/admin/replication/status" "" "$resp_file" "" "--no-keepalive")" || die "could not send the request"
      if [[ "$st_code" == "200" ]] && python3 -B - "$resp_file" "$prev_gens_file" "$out_gens_file" "${allow_missing_db:-false}" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
with open(sys.argv[2], encoding="utf-8") as f:
    prev = json.load(f)
if d.get("ok") is not True or d.get("role") != "primary" or d.get("fenced") is not False or d.get("draining") is not False:
    raise SystemExit("promoted primary not healthy/unfenced yet")
cur = d.get("sources")
if not isinstance(cur, dict) or not cur:
    raise SystemExit("promoted primary missing sources")
missing = sorted(set(prev) - set(cur))
if sys.argv[4] == "true" and "gateway" in cur and missing and not set(cur) - set(prev):
    # It has the database, but the part that uses it did not start.
    print(f"[gateway-roll] WARNING: the promoted primary does not serve {missing}; read its log. The old one follows it only once it does", file=sys.stderr)
    prev = {name: gen for name, gen in prev.items() if name in cur}
if set(cur.keys()) != set(prev.keys()):
    raise SystemExit(f"promoted primary db set mismatch: prev={sorted(prev.keys())} cur={sorted(cur.keys())}")
def parse_gen(s):
    if not isinstance(s, str) or "/" not in s:
        raise SystemExit(f"malformed generation string: {s!r}")
    ident, gen = s.rsplit("/", 1)
    try:
        return ident, int(gen)
    except ValueError:
        raise SystemExit(f"malformed generation counter: {s!r}")
for name, old_s in prev.items():
    old_id, old_gen = parse_gen(old_s)
    new_id, new_gen = parse_gen(cur[name])
    if new_id != old_id or new_gen <= old_gen:
        raise SystemExit(f"db {name} generation did not advance: {old_s} -> {cur[name]}")
with open(sys.argv[3], "w", encoding="utf-8") as out:
    json.dump(cur, out, sort_keys=True)
print("[gateway-roll] promoted primary verified directly (generations strictly advanced)")
PY
      then
        return 0
      fi
    fi
    [[ "$attempt" -eq "$tries" ]] || sleep 5
  done
  die "promoted primary verification failed on $target_url (last /healthz HTTP $hz_code)"
}

verify_public_primary_multi() {
  local target_url="$1"
  local expected_gens_file="$2"
  local probes=5
  local i hz_code st_code
  for i in $(seq 1 "$probes"); do
    hz_code="$(curl -q -sS --no-keepalive -o /dev/null -w '%{http_code}' --max-time 15 "$target_url/healthz" || true)"
    [[ "$hz_code" == "200" ]] || die "public probe $i/$probes $target_url/healthz returned HTTP ${hz_code:-000}"
    local resp_file="$tmp_root/public-probe-${i}.json"
    # The promoted CVM answers on the public origin now.
    st_code="$(curl_with_auth monitor standby GET "$target_url/admin/replication/status" "" "$resp_file" "" "--no-keepalive")" || die "could not send the request"
    [[ "$st_code" == "200" ]] || die "public probe $i/$probes $target_url/admin/replication/status returned HTTP ${st_code:-000}"
    python3 -B - "$resp_file" "$expected_gens_file" "$i" "$probes" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
with open(sys.argv[2], encoding="utf-8") as f:
    want = json.load(f)
i, total = sys.argv[3], sys.argv[4]
if d.get("ok") is not True or d.get("role") != "primary" or d.get("fenced") is not False or d.get("draining") is not False:
    raise SystemExit(f"public probe {i}/{total} unhealthy: role={d.get('role')!r} fenced={d.get('fenced')!r} draining={d.get('draining')!r}")
if d.get("sources") != want:
    raise SystemExit(f"public probe {i}/{total} generation mismatch: got={d.get('sources')!r} want={want!r}")
PY
  done
  printf '[gateway-roll] public verification OK (%s/%s fresh connections matched promoted primary)\n' "$probes" "$probes"
}

# prove_control_key TARGET URL: GET replication status with the control key of
# that target and require 200. A status read changes nothing, and the route
# accepts the replication key, so this shows the key works before any call
# that depends on it.
prove_control_key() {
  local target="$1"
  local target_url="$2"
  local resp_file="$tmp_root/control-key-$target.json"
  local code
  code="$(curl_with_auth replication "$target" GET "$target_url/admin/replication/status" "" "$resp_file")" || die "could not send the request"
  [[ "$code" == "200" ]] || die "the control key for the $target was not accepted on $target_url (GET /admin/replication/status returned HTTP $code); nothing was fenced"
  printf '[gateway-roll] control key accepted on the %s\n' "$target"
}

# fence_error_code FILE prints the error code of a refusal body
# ({"error":"code"} or {"error":{"code":"code"}}); nothing when unreadable.
fence_error_code() {
  python3 -B - "$1" <<'PY' 2>/dev/null || true
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        e = json.load(f).get("error")
except Exception:
    raise SystemExit(0)
if isinstance(e, dict):
    e = e.get("code")
if isinstance(e, str):
    print(e)
PY
}

# refuse_pending_adoption: after check_primary_status, stop a switch or roll
# before it deploys or fences anything while the primary still adopts a
# former primary's settlement journal (its fence would refuse).
refuse_pending_adoption() {
  local rc=0
  python3 -B - "$tmp_root/repl-status.json" <<'PY' 2>/dev/null || rc=$?
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        ja = json.load(f).get("journal_adoption")
except Exception:
    raise SystemExit(2)
raise SystemExit(3 if isinstance(ja, dict) and ja.get("state") == "pending" else 0)
PY
  case "$rc" in
    0) ;;
    3) die "the primary still adopts the former primary's settlement journal (journal_adoption.state=pending); its fence would be refused with journal_adoption_pending. Nothing was deployed or fenced. Wait until journal_adoption.state is done (docs/runbooks/gateway-journal-adoption.md)" ;;
    *) die "could not read the primary's replication status to check its journal adoption; nothing was deployed or fenced" ;;
  esac
}

# refuse_pending_adoption_at URL: refuse_pending_adoption for a path that
# does not run check_primary_status (the roll without --standby-url).
refuse_pending_adoption_at() {
  local code
  code="$(curl_with_auth monitor primary GET "$1/admin/replication/status" "" "$tmp_root/repl-status.json")" || die "could not send the request"
  [[ "$code" == "200" ]] || die "GET $1/admin/replication/status returned HTTP $code; nothing was deployed or fenced"
  refuse_pending_adoption
}

do_fence() {
  local target_url="${1:-$primary_instance_url}"
  local save_gens_to="${2:-}"
  [[ -n "$target_url" ]] || die "--primary-instance-url is required for fence"
  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/fence (drain_timeout_seconds=%s skip_full_hash=%s)\n' "$target_url" "$drain_timeout" "$skip_full_hash"
    printf '[gateway-roll] DRY-RUN verify drained=true and journal_{pending,quarantined,malformed,torn_tails}==0\n'
    return 0
  fi
  require_lock_wrapper_alive
  local resp_file="$tmp_root/fence.json"
  local code
  # Older primaries reject unknown fields, so the option is sent only when set.
  local body="{\"drain_timeout_seconds\":$drain_timeout}"
  [[ "$skip_full_hash" != "true" ]] || body="{\"drain_timeout_seconds\":$drain_timeout,\"skip_full_hash\":true}"
  local fenced_before="$fenced_this_run"
  fenced_this_run=true
  code="$(curl_with_auth replication primary POST "$target_url/admin/replication/fence" "$body" "$resp_file" "$((drain_timeout + 15 + fence_prepare_timeout))")" || die "could not send the request"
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
    for w in d.get("warnings") or []:
        print(f"[gateway-roll] WARNING: {w}", file=sys.stderr)
    ja = d.get("journal_adoption")
    if isinstance(ja, dict):
        fields = ("state", "reason", "unsealed", "revalidate_remaining", "quarantined", "held_mirror", "last_error")
        summary = ", ".join(f"{k}={ja.get(k)!r}" for k in fields if k in ja)
        print(f"[gateway-roll] fence HTTP {code} journal_adoption: {summary}", file=sys.stderr)
PY
    if [[ "$code" == "409" && "$(fence_error_code "$resp_file")" == "journal_adoption_pending" ]]; then
      # Refused before the fence (fenced=false) or while draining (fenced=true):
      # what the primary reports decides, not this run's attempt.
      if python3 -B -c 'import json,sys; sys.exit(0 if json.load(open(sys.argv[1], encoding="utf-8")).get("fenced") is False else 1)' "$resp_file" 2>/dev/null; then
        fenced_this_run=false
        die "the primary has not finished adopting the former primary's settlement journal (journal_adoption_pending); it is NOT fenced and still serves. Wait until journal_adoption.state in its /admin/replication/status is done (docs/runbooks/gateway-journal-adoption.md), then roll again"
      fi
      die "the primary has not finished adopting the former primary's settlement journal (journal_adoption_pending) and did not report itself unfenced. Check /admin/replication/status; once journal_adoption.state is done fence again, or unfence it (docs/runbooks/gateway-journal-adoption.md)"
    fi
    if [[ "$code" == "409" ]] && grep -q '"replication_fence_prepare_failed"' "$resp_file"; then
      fenced_this_run=false
      die "the primary could not hash its databases before fencing; it is NOT fenced and still serves. Retry, or use --skip-full-hash"
    fi
    if [[ "$code" == "409" ]] && grep -q '"replication_peer_not_standby"' "$resp_file"; then
      fenced_this_run=false
      die "the other gateway is not a standby; the primary is NOT fenced and still serves"
    fi
    if [[ "$code" == "400" ]]; then
      fenced_this_run="$fenced_before"
      die "the primary rejected the fence request (HTTP 400) and did not act on it. It may still be fenced from an earlier run: check /admin/replication/status. An older primary does not know --skip-full-hash"
    fi
    die "POST /admin/replication/fence returned HTTP $code"
  fi
  python3 -B - "$resp_file" "$save_gens_to" <<'PY'
import json, sys
path, save_to = sys.argv[1], sys.argv[2]
with open(path, encoding="utf-8") as f:
    d = json.load(f)
counters = ("journal_pending", "journal_quarantined", "journal_malformed", "journal_torn_tails")
if d.get("drained") is not True:
    raise SystemExit(f"fence did not drain cleanly: drained={d.get('drained')!r}")
for k in counters:
    v = d.get(k)
    if type(v) is not int or v != 0:
        raise SystemExit(f"fence journal not clean: {k}={v!r} (expected int 0)")
for w in d.get("warnings") or []:
    print(f"[gateway-roll] WARNING: {w}", file=sys.stderr)
if save_to:
    sources = d.get("sources")
    if not isinstance(sources, dict) or not sources:
        raise SystemExit("fence response did not include non-empty sources map")
    with open(save_to, "w", encoding="utf-8") as out:
        json.dump(sources, out, sort_keys=True)
print("[gateway-roll] primary fenced and drained (all 4 journal counters == 0)")
PY
}

do_unfence() {
  [[ -n "$primary_instance_url" ]] || die "--primary-instance-url is required for unfence"
  if [[ "$dry_run" == "true" ]]; then
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/unfence\n' "$primary_instance_url"
    return 0
  fi
  require_lock_wrapper_alive
  local resp_file="$tmp_root/unfence.json"
  local code
  local body="{}"
  # Undoing a switch: the standby itself said that it was not promoted, or was
  # never asked.
  if [[ "$force" == "true" || "$switch_phase" == "fenced" ]]; then
    body='{"force":true}'
  fi
  code="$(curl_with_auth replication primary POST "$primary_instance_url/admin/replication/unfence" "$body" "$resp_file")" || die "could not send the request"
  if [[ "$code" == "409" ]] && grep -q '"replication_peer_unclear"' "$resp_file"; then
    die "the other gateway does not answer as a standby and may be about to serve; nothing was unfenced. Check that it was not promoted, then repeat with --force"
  fi
  [[ "$code" == "200" ]] || die "POST /admin/replication/unfence returned HTTP $code"
  fenced_this_run=false
  printf '[gateway-roll] primary unfenced\n'
}

stage_and_deploy() {
  local role="$1"
  local cvm_id="$2"
  local env_file="$3"
  [[ "$dry_run" == "true" ]] || require_lock_wrapper_alive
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
  env "${scrub_env[@]}" python3 -B "$repo_root/scripts/check_tee_compose.py" --require-pinned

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
    env "${scrub_env[@]}" "$phala_bin" deploy -e "$env_abs" --pre-launch-script pre-launch.sh --cvm-id "$cvm_id" --wait
  )
}

run_preflight() {
  env "${scrub_env[@]}" python3 -B "$repo_root/scripts/check_tee_compose.py" --require-pinned
  if [[ -n "$standby_env" ]]; then
    validate_env_file "$tee_dir/docker-compose.standby.yaml" "$standby_env"
  fi
  if [[ -n "$prod_env" ]]; then
    validate_env_file "$tee_dir/docker-compose.prod.yaml" "$prod_env"
  fi
  check_same_relay_ref
  check_schema_gate
  if [[ "$skip_public_check" != "true" ]]; then
    # Parses the rendered Caddyfiles with the pinned Caddy image; says so and
    # goes on when docker is not installed.
    env "${scrub_env[@]}" python3 -B "$repo_root/scripts/check_tee_caddyfile.py"
    env "${scrub_env[@]}" python3 -B - "$tee_dir" <<'PY'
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
    env "${scrub_env[@]}" python3 -B -P "$tee_dir/image_inputs.py" check-public --compose "$tee_dir/docker-compose.prod.yaml"
  fi
  if [[ "$mode" == "preflight" && "$target_sources" -gt 0 ]]; then
    enclave_gate "--mode preflight"
  fi
  if [[ -n "$primary_url" ]]; then
    if [[ "$dry_run" == "true" && -z "$(call_keys monitor primary)" ]]; then
      printf '[gateway-roll] DRY-RUN skip live primary status check (no key provided)\n'
    else
      require_key monitor primary
      check_primary_status
    fi
  fi
}

# The three origins must differ: the public one, and one per instance.
check_distinct_origins() {
  python3 -B - "$primary_url" "$primary_instance_url" "$standby_url" <<'PY'
import sys, urllib.parse
def canon(raw):
    p = urllib.parse.urlsplit(raw)
    host = (p.hostname or "").lower().rstrip(".")
    port = p.port
    if port is None:
        port = 443 if p.scheme == "https" else 80
    return (p.scheme.lower(), host, port)
vals = [canon(x) for x in sys.argv[1:]]
if len(set(vals)) != len(vals):
    raise SystemExit("--primary-url, --primary-instance-url, and --standby-url must be distinct origins")
PY
}

# --- switch -----------------------------------------------------------------

# switch_status TARGET URL prints one word for the state of that instance:
#   standby    follows the primary, or is ready to
#   promoting  a promotion is running
#   partial    a promotion stopped half way; it can only be finished
#   promoted   promoted, about to start as the primary
#   primary, fenced
#   resetting     a demote-reset runs, or is done and the restart is due
#   demoting      a demote-reset failed; it can be sent again
#   held       refuses to serve until an operator decides
#   settling   held, and still brings what its answers left to the peer
#   none       no usable answer
# The answer is kept in $tmp_root/switch-status-TARGET.json.
switch_status() {
  local target="$1"
  local target_url="$2"
  local resp_file="$tmp_root/switch-status-$target.json"
  local code
  rm -f -- "$resp_file"
  code="$(curl_with_auth monitor "$target" GET "$target_url/admin/replication/status" "" "$resp_file" 5 --no-keepalive 2>/dev/null)" || code="000"
  if [[ "$code" != "200" ]]; then
    printf 'none'
    return 0
  fi
  python3 -B - "$resp_file" <<'PY'
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        d = json.load(f)
except ValueError:
    d = None
word = "none"
if isinstance(d, dict) and d.get("ok") is True:
    role = d.get("role")
    if role == "standby":
        if d.get("promoted") is True:
            word = "promoted"
        elif d.get("follower_halted") is True:
            word = "partial"
        elif d.get("follower_paused") is True:
            word = "promoting"
        else:
            word = "standby"
    elif role == "primary":
        if d.get("demoting") is not False or d.get("demoted") is not False:
            # A gateway without demote_running does not say which it is.
            running = d.get("demote_running", True) is not False or d.get("demoted") is not False
            word = "resetting" if running else "demoting"
        else:
            word = "fenced" if d.get("fenced") is not False else "primary"
    elif role == "held":
        word = "settling" if d.get("answers_pending") is True else "held"
sys.stdout.write(word)
PY
}

require_automatic_role() {
  local target="$1"
  local target_url="$2"
  [[ "$(switch_status "$target" "$target_url")" != "none" ]] || die "no status from the $target at $target_url"
  python3 -B - "$tmp_root/switch-status-$target.json" "$target" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
if d.get("automatic_role") is not True:
    raise SystemExit(f"[gateway-roll] ERROR: the {sys.argv[2]} does not run with the automatic role; --mode switch needs it on both gateways (use --mode roll)")
PY
}

# switch_verified_at prints when the standby last verified each database.
switch_verified_at() {
  [[ "$(switch_status standby "$standby_url")" == "standby" ]] || return 1
  python3 -B - "$tmp_root/switch-status-standby.json" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    dbs = json.load(f).get("databases") or {}
for name in sorted(dbs):
    print(name, dbs[name].get("verified_at"))
PY
}

# switch_prepare does the slow part of the handoff while the primary serves:
# it hashes the databases, and the standby then makes a pass from that hash.
# The fenced final pass is left with the last changes. Nothing depends on it
# but the length of the interruption.
switch_prepare() {
  require_lock_wrapper_alive
  local resp_file="$tmp_root/switch-prepare.json"
  local code before now deadline
  # Also refuses when the primary reaches no standby.
  local body='{"prepare_only":true}'
  [[ "$skip_full_hash" != "true" ]] || body='{"prepare_only":true,"skip_full_hash":true}'
  code="$(curl_with_auth replication primary POST "$primary_instance_url/admin/replication/fence" "$body" "$resp_file" "$((fence_prepare_timeout + 15))")" || die "could not send the request"
  if [[ "$code" == "409" && "$(fence_error_code "$resp_file")" == "journal_adoption_pending" ]]; then
    die "the primary has not finished adopting the former primary's settlement journal (journal_adoption_pending); it is NOT fenced and still serves. Wait until journal_adoption.state in its /admin/replication/status is done (docs/runbooks/gateway-journal-adoption.md), then switch again"
  fi
  [[ "$code" == "200" ]] || die "the primary could not prepare the handoff (HTTP $code: $(head -c 512 "$resp_file" 2>/dev/null || true)); it is not fenced and still serves"
  [[ "$skip_full_hash" != "true" ]] || return 0
  before="$(switch_verified_at)" || die "the standby at $standby_url does not follow; nothing was fenced"
  deadline=$((SECONDS + 180))
  while [[ "$SECONDS" -lt "$deadline" ]]; do
    if now="$(switch_verified_at)" && python3 -B - "$before" "$now" <<'PY'
import sys
before, now = (dict(line.rsplit(" ", 1) for line in arg.splitlines()) for arg in sys.argv[1:])
raise SystemExit(0 if now and all(at not in ("None", before.get(name)) for name, at in now.items()) else 1)
PY
    then
      printf '[gateway-roll] databases hashed, and the standby caught up\n'
      return 0
    fi
    sleep 1
  done
  die "the standby made no verified pass within 180s; nothing was fenced"
}

# switch_promote sends the live promote and goes on until its outcome is
# known: switch_phase is "promoted" on return. When the standby reports that
# it was not promoted, it sets "fenced" and stops the script, which unfences.
switch_promote() {
  require_lock_wrapper_alive
  local resp_file="$tmp_root/switch-promote.json"
  local sync_final=true
  local sends=0
  local deadline=$((SECONDS + 420))
  local code state unknown
  while :; do
    sends=$((sends + 1))
    switch_phase="promoting"
    : > "$resp_file"
    code="$(curl_with_auth replication standby POST "$standby_url/admin/replication/promote" "{\"dry_run\":false,\"sync_final\":$sync_final}" "$resp_file" 330)" || code="000"
    if [[ "$code" == "200" ]]; then
      switch_phase="promoted"
      printf '[gateway-roll] standby promoted\n'
      return 0
    fi
    printf '[gateway-roll] WARNING: promote returned HTTP %s: %s\n' "$code" "$(head -c 512 "$resp_file" 2>/dev/null || true)" >&2
    unknown=true
    while [[ "$unknown" == "true" ]]; do
      state="$(switch_status standby "$standby_url")"
      case "$state" in
        promoted|primary)
          switch_phase="promoted"
          printf '[gateway-roll] standby promoted (its answer was lost)\n'
          return 0
          ;;
        partial)
          sync_final=false
          unknown=false
          ;;
        standby)
          unknown=false
          ;;
        *) # promoting, starting, or not reachable
          [[ "$SECONDS" -lt "$deadline" ]] || die "the outcome of the promote is unknown: $standby_url reports '$state'"
          sleep 1
          ;;
      esac
    done
    if [[ "$state" == "standby" && ( "$code" != "000" || "$sends" -ge 2 ) ]]; then
      switch_phase="fenced"
      die "the standby refused the promotion and still follows"
    fi
    if [[ "$sends" -ge 5 ]]; then
      die "the promotion is still half done after $sends attempts"
    fi
    sleep 1
  done
}

# switch_wait_primary PREV_GENS OUT_GENS waits until the promoted gateway
# serves with newer generations of the same databases.
switch_wait_primary() {
  local deadline=$((SECONDS + 120))
  while [[ "$SECONDS" -lt "$deadline" ]]; do
    if ( attempts=1 allow_missing_db=true verify_promoted_primary_gens "$standby_url" "$1" "$2" ) 2>"$tmp_root/switch-wait.err"; then
      cat "$tmp_root/switch-wait.err" >&2 || true
      return 0
    fi
    sleep 0.3
  done
  cat "$tmp_root/switch-wait.err" >&2 || true
  die "the promoted gateway does not serve on $standby_url"
}

# switch_wait_public NEW_GENS waits until the public origin reaches the new
# primary, so that its listener is open before the old one closes. While both
# are open a connection may land on either. It fails after 30 s, before the old
# gateway is demoted: until then that one still forwards what it gets.
switch_wait_public() {
  local deadline=$((SECONDS + 30))
  local resp_file="$tmp_root/switch-public.json"
  local code
  while [[ "$SECONDS" -lt "$deadline" ]]; do
    code="$(curl_with_auth monitor standby GET "$primary_url/admin/replication/status" "" "$resp_file" 5 --no-keepalive 2>/dev/null)" || code="000"
    if [[ "$code" == "200" ]] && python3 -B - "$resp_file" "$1" <<'PY' 2>/dev/null
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
with open(sys.argv[2], encoding="utf-8") as f:
    want = json.load(f)
raise SystemExit(0 if d.get("sources") == want else 1)
PY
    then
      printf '[gateway-roll] the public origin reaches the new primary\n'
      return 0
    fi
    sleep 0.3
  done
  die "the public origin does not reach the new primary. The old one still forwards requests to it, so nothing is demoted. Check the listener of the new primary, then run --mode demote-primary for the old one"
}

# switch_hold_counters prints what the old primary says about held requests.
switch_hold_counters() {
  [[ "$(switch_status primary "$primary_instance_url")" != "none" ]] || return 0
  python3 -B - "$tmp_root/switch-status-primary.json" <<'PY' || true
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    hold = json.load(f).get("hold")
if isinstance(hold, dict):
    names = ("held", "held_bytes", "held_total", "refused", "forwards", "forwarded_total")
    print("[gateway-roll] requests held by the old primary: " + " ".join(f"{n}={int(hold.get(n) or 0)}" for n in names))
PY
}

# switch_demote PREV_GENS resets the old primary; a lost answer or a refusal
# that can pass is tried again.
switch_demote() {
  local attempt demote_state
  switch_hold_counters
  for attempt in 1 2 3 4 5; do
    require_lock_wrapper_alive
    if ( do_demote_primary "$primary_instance_url" "$1" ); then
      return 0
    fi
    sleep 2
    # A reset that still runs is no failed attempt.
    wait_demote_reset "$primary_instance_url"
    if [[ "$demote_state" == "standby" ]]; then
      printf '[gateway-roll] the old primary already follows\n'
      return 0
    fi
    printf '[gateway-roll] WARNING: demote-reset attempt %s failed; the old primary reports %s\n' "$attempt" "$demote_state" >&2
  done
  die "could not demote the old primary"
}

# switch_cleanup reports, and undoes a fence that no promotion followed. The
# primary itself refuses an unfence once a peer took over.
switch_cleanup() {
  in_switch_cleanup=true
  case "$switch_phase" in
    fenced)
      printf '[gateway-roll] the standby was not promoted; unfencing the primary\n' >&2
      switch_hold_counters >&2
      local attempt
      for attempt in 1 2 3; do
        if ( do_unfence ); then
          printf '[gateway-roll] switch aborted; the primary serves again\n' >&2
          return 0
        fi
        sleep 1
      done
      printf '[gateway-roll] CRITICAL: the primary is still FENCED. Run --mode unfence.\n' >&2
      ;;
    promoting)
      printf '[gateway-roll] CRITICAL: the outcome of the promotion is unknown and the primary stays FENCED. Read %s/admin/replication/status: if it is a standby with promoted=false, follower_paused=false and follower_halted=false, run --mode unfence; if follower_paused=true, wait; if follower_halted=true, send promote again with sync_final=false; otherwise run --mode demote-primary.\n' "$standby_url" >&2
      ;;
    promoted)
      printf '[gateway-roll] CRITICAL: the standby WAS PROMOTED; do NOT unfence the old primary. Once %s serves, run --mode demote-primary for the old one if it is not a standby yet.\n' "$standby_url" >&2
      ;;
  esac
}

run_switch() {
  check_distinct_origins
  check_same_relay_ref
  check_schema_gate
  if [[ "$dry_run" == "true" ]]; then
    if [[ "$target_sources" -gt 0 ]]; then
      enclave_gate "--mode switch"
    else
      printf '[gateway-roll] DRY-RUN enclave release manifest gate not run (no --target-* option); a real switch needs one\n'
    fi
    printf '[gateway-roll] DRY-RUN switch: %s hands over to %s\n' "$primary_instance_url" "$standby_url"
    write_roll_marker "${roll_target:-switch}"
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/fence (prepare_only=true); wait for a pass of the standby\n' "$primary_instance_url"
    do_fence "$primary_instance_url"
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/promote (dry_run=false, sync_final=true)\n' "$standby_url"
    printf '[gateway-roll] DRY-RUN wait until %s serves with newer generations and %s reaches it\n' "$standby_url" "$primary_url"
    printf '[gateway-roll] DRY-RUN POST %s/admin/replication/demote-reset (confirm=reset-fenced-primary)\n' "$primary_instance_url"
    printf '[gateway-roll] DRY-RUN wait until %s follows; verify 5 fresh connections on %s\n' "$primary_instance_url" "$primary_url"
    return 0
  fi
  local prev_gens_file="$tmp_root/primary-gens.json"
  local new_gens_file="$tmp_root/new-primary-gens.json"
  # Before anything is fenced: the standby must run a listed compose_hash.
  enclave_gate "--mode switch"
  require_automatic_role primary "$primary_instance_url"
  require_automatic_role standby "$standby_url"
  check_primary_status "$primary_instance_url"
  refuse_pending_adoption
  check_standby_status "$standby_url" true || die "the standby at $standby_url is not ready"
  prove_control_key standby "$standby_url"
  prove_control_key primary "$primary_instance_url"
  write_roll_marker "${roll_target:-switch}"
  switch_prepare
  local started="$SECONDS"
  switch_phase="fenced"
  do_fence "$primary_instance_url" "$prev_gens_file"
  switch_promote
  switch_wait_primary "$prev_gens_file" "$new_gens_file"
  printf '[gateway-roll] the new primary serves %ss after the fence was requested\n' "$((SECONDS - started))"
  switch_wait_public "$new_gens_file"
  switch_demote "$prev_gens_file"
  wait_standby_ready "$primary_instance_url" parity primary
  # Again: a restart in the meantime raised the generations.
  switch_wait_primary "$prev_gens_file" "$new_gens_file"
  verify_public_primary_multi "$primary_url" "$new_gens_file"
  switch_phase=""
  fenced_this_run=false
  remove_roll_marker
  printf '[gateway-roll] switch complete: %s is the primary, %s follows\n' "$standby_url" "$primary_instance_url"
}

verify_post_roll() {
  local attempt hz_code
  for attempt in 1 2 3 4 5 6; do
    hz_code="$(curl -q -sS -o /dev/null -w '%{http_code}' --max-time 15 "$primary_url/healthz" || true)"
    [[ -n "$hz_code" ]] || hz_code="000"
    # The promoted CVM answers on the public origin now.
    if [[ "$hz_code" == "200" ]] && ( check_primary_status "$primary_url" "" "" standby ); then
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
    require_peer_env_for_relay_ref "$standby_env"
    check_same_relay_ref
    target_lbl="${roll_target:-$standby_cvm_id}"
    write_roll_marker "$target_lbl"
    stage_and_deploy standby "$standby_cvm_id" "$standby_env"
    remove_roll_marker
    ;;
  demote-primary)
    target_inst="$primary_instance_url"
    gens_file="$tmp_root/demote-gens.json"
    st_file="$tmp_root/demote-precheck.json"
    st_code="$(curl_with_auth monitor primary GET "$target_inst/admin/replication/status" "" "$st_file")" || die "could not send the request"
    [[ "$st_code" == "200" ]] || die "GET $target_inst/admin/replication/status returned HTTP $st_code"
    python3 -B - "$st_file" "$gens_file" "$force$accept_pending_journal" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    d = json.load(f)
# A held gateway has a primary's databases and does not serve; it makes its
# own checks with the peer.
if d.get("role") != "held" and (d.get("role") != "primary" or d.get("fenced") is not True or d.get("drained") is not True):
    raise SystemExit(f"primary must be fenced+drained before demote-primary: role={d.get('role')!r} fenced={d.get('fenced')!r} drained={d.get('drained')!r}")
if d.get("role") != "held" and "true" in sys.argv[3]:
    raise SystemExit("--force and --accept-pending-journal apply to a held gateway only")
sources = d.get("sources")
if not isinstance(sources, dict) or not sources:
    raise SystemExit("primary status missing non-empty sources")
with open(sys.argv[2], "w", encoding="utf-8") as out:
    json.dump(sources, out, sort_keys=True)
PY
    if [[ "$dry_run" == "true" ]]; then
      printf '[gateway-roll] DRY-RUN POST %s/admin/replication/demote-reset (confirm=reset-fenced-primary)\n' "$target_inst"
      exit 0
    fi
    do_demote_primary "$target_inst" "$gens_file"
    ;;
  manifest-check)
    enclave_gate "--mode manifest-check"
    ;;
  manifest-publish)
    run_manifest_publish
    ;;
  deploy-prod)
    # The env files are checked before anything else is touched.
    validate_env_file "$tee_dir/docker-compose.prod.yaml" "$prod_env"
    if [[ -n "$standby_env" ]]; then
      validate_env_file "$tee_dir/docker-compose.standby.yaml" "$standby_env"
    fi
    require_peer_env_for_relay_ref "$prod_env"
    check_same_relay_ref
    # Never onto the CVM that serves: the compose would go live unlisted.
    if [[ "$dry_run" == "true" ]]; then
      if [[ -z "$standby_url" && "$allow_unlisted_compose_hash" != "true" ]]; then
        printf '[gateway-roll] DRY-RUN a real run refuses: --mode deploy-prod needs --standby-url\n' >&2
      elif [[ -n "$standby_url" && -z "$expect_instance_id" && "$allow_unlisted_compose_hash" != "true" ]]; then
        printf '[gateway-roll] DRY-RUN a real run refuses: --mode deploy-prod needs the standby'"'"'s instance id (--standby-instance-id)\n' >&2
      elif [[ -n "$expect_instance_id" ]]; then
        printf '[gateway-roll] DRY-RUN check that --prod-cvm-id %s has instance id %s and that %s answers as a standby\n' "$prod_cvm_id" "$expect_instance_id" "$standby_url"
        if [[ -n "$target_attestation_url" ]]; then
          printf '[gateway-roll] DRY-RUN after the deploy, measure %s\n' "$target_attestation_url"
        elif [[ -n "$target_phala_cvm_id" ]]; then
          printf '[gateway-roll] DRY-RUN after the deploy, measure Phala Cloud CVM attestation for %s\n' "$target_phala_cvm_id"
        fi
      fi
    else
      if [[ -n "$standby_url" ]]; then
        check_standby_status "$standby_url" false || die "--standby-url does not answer as a standby; refusing --mode deploy-prod onto a CVM that may serve"
        require_prod_cvm_is_standby
      elif [[ "$allow_unlisted_compose_hash" == "true" ]]; then
        warn_unlisted_bypass "--mode deploy-prod without --standby-url: the target CVM is not confirmed to be the standby"
      else
        die "--mode deploy-prod needs --standby-url (the target CVM's instance origin, checked to be the standby) so an unlisted compose never goes live; --allow-unlisted-compose-hash only for the legacy promote-then-deploy sequence"
      fi
    fi
    stage_and_deploy prod "$prod_cvm_id" "$prod_env"
    if [[ -n "$roll_marker" ]]; then
      if [[ "$dry_run" == "true" ]]; then
        printf '[gateway-roll] DRY-RUN remove roll marker %s\n' "$roll_marker"
      else
        marker_written=true
        remove_roll_marker || true
      fi
    fi
    if [[ ( -n "$target_attestation_url" || -n "$target_phala_cvm_id" ) && "$dry_run" != "true" ]]; then
      report_deployed_target
    elif [[ "$target_sources" -eq 0 ]]; then
      printf '[gateway-roll] note: --mode switch checks the enclave release manifest before it hands traffic to this CVM; run --mode manifest-publish for it first\n'
    fi
    ;;
  switch)
    run_switch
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
    if [[ -n "$standby_url" ]]; then
      [[ -n "$primary_instance_url" ]] || die "--primary-instance-url is required for zero-SSH roll (--standby-url)"
      validate_cvm_id "--prod-cvm-id" "$prod_cvm_id"
      if [[ "$(printf '%s' "$prod_cvm_id" | tr '[:upper:]' '[:lower:]')" == "$(printf '%s' "$standby_cvm_id" | tr '[:upper:]' '[:lower:]')" ]]; then
        die "--standby-cvm-id must differ from --prod-cvm-id during --mode $mode"
      fi
      validate_env_file "$tee_dir/docker-compose.standby.yaml" "$former_primary_standby_env"
      check_distinct_origins
    fi
    check_working_tree_matches_to_ref
    run_preflight
    # The prod compose goes live during this run and cannot be measured
    # first; releases go deploy-prod onto the standby -> manifest-publish ->
    # switch instead.
    if [[ "$allow_unlisted_compose_hash" == "true" ]]; then
      warn_unlisted_bypass "--mode $mode puts a compose live that is not measured or checked against the release manifest or deny list"
    elif [[ "$dry_run" == "true" ]]; then
      printf '[gateway-roll] DRY-RUN a real --mode %s needs --allow-unlisted-compose-hash (its compose cannot be checked against the release manifest before it goes live)\n' "$mode"
    else
      die "--mode $mode puts a compose live that cannot be checked against the enclave release manifest first; use deploy-prod onto the standby, manifest-publish and switch, or pass --allow-unlisted-compose-hash in an emergency"
    fi
    if [[ -n "$standby_url" ]]; then
      if [[ "$dry_run" == "true" ]]; then
        printf '[gateway-roll] DRY-RUN zero-SSH roll: preflight %s and %s\n' "$primary_instance_url" "$standby_url"
        target_lbl="${roll_target:-$standby_cvm_id}"
        write_roll_marker "$target_lbl"
        stage_and_deploy standby "$standby_cvm_id" "$standby_env"
        printf '[gateway-roll] DRY-RUN wait standby ready on %s\n' "$standby_url"
        printf '[gateway-roll] DRY-RUN GET /admin/replication/status with the control key on %s and %s\n' "$standby_url" "$primary_instance_url"
        do_fence "$primary_instance_url"
        printf '[gateway-roll] DRY-RUN POST %s/admin/replication/promote (dry_run=true, sync_final=true)\n' "$standby_url"
        printf '[gateway-roll] DRY-RUN POST %s/admin/replication/promote (dry_run=false, sync_final=true)\n' "$standby_url"
        stage_and_deploy prod "$standby_cvm_id" "$prod_env"
        printf '[gateway-roll] DRY-RUN verify promoted primary directly on %s (generation > previous)\n' "$standby_url"
        printf '[gateway-roll] DRY-RUN POST %s/admin/replication/demote-reset (confirm=reset-fenced-primary)\n' "$primary_instance_url"
        stage_and_deploy standby "$prod_cvm_id" "$former_primary_standby_env"
        printf '[gateway-roll] DRY-RUN wait former primary standby on %s\n' "$primary_instance_url"
        printf '[gateway-roll] DRY-RUN verify 5 fresh connections on %s match promoted primary\n' "$primary_url"
        remove_roll_marker
        exit 0
      fi
      check_primary_status "$primary_instance_url"
      refuse_pending_adoption
      check_standby_status "$standby_url" true || die "standby preflight failed on $standby_url"
      target_lbl="${roll_target:-$standby_cvm_id}"
      write_roll_marker "$target_lbl"
      stage_and_deploy standby "$standby_cvm_id" "$standby_env"
      wait_standby_ready "$standby_url" true
      prev_gens_file="$tmp_root/primary-gens.json"
      new_gens_file="$tmp_root/new-primary-gens.json"
      prove_control_key standby "$standby_url"
      prove_control_key primary "$primary_instance_url"
      do_fence "$primary_instance_url" "$prev_gens_file"
      do_standby_promote_http "$standby_url" true
      do_standby_promote_http "$standby_url" false
      stage_and_deploy prod "$standby_cvm_id" "$prod_env"
      verify_promoted_primary_gens "$standby_url" "$prev_gens_file" "$new_gens_file"
      do_demote_primary "$primary_instance_url" "$prev_gens_file"
      stage_and_deploy standby "$prod_cvm_id" "$former_primary_standby_env"
      wait_standby_ready "$primary_instance_url" parity primary
      verify_public_primary_multi "$primary_url" "$new_gens_file"
      fenced_this_run=false
      remove_roll_marker
      if [[ -n "$derived_target_url" ]]; then
        # Done and unfenced; the promoted CVM serves this compose: say whether apps accept it.
        target_attestation_url="$derived_target_url"
        target_sources=1
        report_deployed_target false
      fi
      exit 0
    fi
    # Before the standby deploy: the fence would refuse a pending adoption.
    if [[ "$dry_run" == "true" ]]; then
      printf '[gateway-roll] DRY-RUN GET %s/admin/replication/status: refuse while journal_adoption.state is pending\n' "$primary_instance_url"
    else
      refuse_pending_adoption_at "$primary_instance_url"
    fi
    target_lbl="${roll_target:-$standby_cvm_id}"
    write_roll_marker "$target_lbl"
    stage_and_deploy standby "$standby_cvm_id" "$standby_env"
    if [[ "$dry_run" != "true" ]]; then
      prove_control_key primary "$primary_instance_url"
    fi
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
      require_lock_wrapper_alive
      printf '[gateway-roll] running standby sync-final and promote hook\n'
      env "${scrub_env[@]}" bash -c "$standby_exec_cmd"
    else
      die "standby fenced and updated; run stop -> -sync-final -> -promote-dry-run -> -promote with --env-file $standby_env (see deploy/tee/README.md), then re-run with --mode deploy-prod --prod-cvm-id $standby_cvm_id --allow-unlisted-compose-hash (plus --peer-env <the other CVM's env file> when relay buyer reference values are set)"
    fi
    stage_and_deploy prod "$standby_cvm_id" "$prod_env"
    verify_post_roll
    fenced_this_run=false
    remove_roll_marker
    ;;
esac
