#!/usr/bin/env bash
# One-time cutover of the Pearl gateway from the legacy single unit
# (macprovider-gateway.service on 127.0.0.1:9443) to blue/green colors behind
# a stable nginx loopback listener on 127.0.0.1:9443.
#
# Run as root on the station, from a checkout of the merged release, in a
# quiet period, only after:
#   * the running legacy gateway is a build with blue/green instance
#     ownership (it accepts --instance), and
#   * the legacy process runs with MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS=360
#     (gateway/dist unit, restarted).
#
# Steps (ops/runbooks/pearl-gateway-bluegreen.md):
#   1. start the first color next to the legacy unit (ownership keeps their
#      reservations and settlement journals apart), make it the boot unit,
#      and validate the nginx loopback listener;
#   2. stop the legacy unit: it closes 127.0.0.1:9443 at once and drains its
#      in-flight streams; nginx takes the port over (a short gap for new
#      requests, once);
#   3. after the legacy process has exited, mark its journal retired so the
#      color adopts any settlement it left, and mask the legacy unit;
#   4. record the active color for the updater.
# --dry-run checks every precondition without changing anything.
set -euo pipefail
umask 077

usage() {
  cat <<'USAGE' >&2
usage: gateway-bluegreen-cutover.sh --journal-dir DIR --listen ADDR [--color blue|green]
         [--dist DIR] [--nginx-site PATH] [--dry-run]

  --journal-dir   the legacy gateway's settlement journal directory
                  (settlement.journal_dir, or <dir of storage.db_path>/settlement-journal)
  --listen        the first color's loopback listen address, 127.0.0.1:PORT or
                  [::1]:PORT with PORT 10000-65535; must equal the updater's
                  PEARL_UPDATER_GATEWAY_<COLOR>_LISTEN
  --color         first active color (default blue)
  --dist          directory with macprovider-gateway@.service and
                  nginx-gateway-bluegreen.conf (default: gateway/dist of this checkout)
  --nginx-site    where to enable the loopback listener
                  (default /etc/nginx/sites-enabled/macprovider-gateway-bluegreen.conf)
USAGE
  exit 2
}

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
JOURNAL_DIR=""
COLOR="blue"
LISTEN=""
DIST="$HERE/../../gateway/dist"
NGINX_SITE="/etc/nginx/sites-enabled/macprovider-gateway-bluegreen.conf"
DRY_RUN=0
INSTALL_ROOT="/opt/macprovider"
STATE_ROOT="/var/lib/malibu-station-updater"
UPSTREAM="/etc/nginx/macprovider/gateway-active-upstream.conf"
ENV_DIR="/etc/macprovider"
SERVICE_USER="macprovider"
LEGACY_UNIT="macprovider-gateway.service"
LEGACY_UNIT_FILE="/etc/systemd/system/macprovider-gateway.service"
UPDATER_LOCK="/run/lock/malibu-station-updater.lock"

while [ $# -gt 0 ]; do
  case "$1" in
    --journal-dir) JOURNAL_DIR="${2:-}"; shift 2 ;;
    --color) COLOR="${2:-}"; shift 2 ;;
    --listen) LISTEN="${2:-}"; shift 2 ;;
    --dist) DIST="${2:-}"; shift 2 ;;
    --nginx-site) NGINX_SITE="${2:-}"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    *) usage ;;
  esac
done

die() { echo "cutover: $*" >&2; exit 1; }
say() { echo "cutover: $*" >&2; }

case "$COLOR" in
  blue | green) ;;
  *) die "--color must be blue or green" ;;
esac
[ -n "$JOURNAL_DIR" ] && [ -n "$LISTEN" ] || usage
[[ "$LISTEN" =~ ^(127\.0\.0\.1|\[::1\]):([0-9]{5})$ ]] || die "--listen must be 127.0.0.1:PORT or [::1]:PORT"
port="${BASH_REMATCH[2]}"
[ "$port" -ge 10000 ] && [ "$port" -le 65535 ] || die "--listen port must be 10000-65535 (above every station service port)"
[ "$(id -u)" -eq 0 ] || die "run as root"
UNIT="macprovider-gateway@${COLOR}.service"

# The updater must not run while the layout changes; held to the end.
if [ ! -e "$UPDATER_LOCK" ]; then
  install -m 0600 -o root -g root /dev/null "$UPDATER_LOCK"
fi
exec 9>"$UPDATER_LOCK"
flock -n 9 || die "the Pearl updater is running"

# --- preconditions (read-only) -------------------------------------------
[ ! -L "$JOURNAL_DIR" ] && [ -d "$JOURNAL_DIR" ] || die "journal directory $JOURNAL_DIR is missing or a symlink"
[ "$(stat -c '%U' "$JOURNAL_DIR")" = "$SERVICE_USER" ] || die "journal directory $JOURNAL_DIR is not owned by $SERVICE_USER"
[ -f "$DIST/macprovider-gateway@.service" ] || die "missing $DIST/macprovider-gateway@.service"
[ -f "$DIST/nginx-gateway-bluegreen.conf" ] || die "missing $DIST/nginx-gateway-bluegreen.conf"
[ -f "$LEGACY_UNIT_FILE" ] && [ ! -L "$LEGACY_UNIT_FILE" ] || die "$LEGACY_UNIT_FILE is not the regular unit file this script expects"
systemctl is-active --quiet "$LEGACY_UNIT" || die "$LEGACY_UNIT is not running"
for color in blue green; do
  state="$(systemctl show --property=ActiveState --value "macprovider-gateway@${color}.service")"
  case "$state" in
    inactive | failed) ;;
    *) die "macprovider-gateway@${color}.service is $state" ;;
  esac
done
[ ! -e "$STATE_ROOT/active-transaction.json" ] || die "an updater transaction is active; reconcile it first"
[ ! -e "$UPSTREAM" ] || die "$UPSTREAM already exists; see the runbook's recovery section"
[ ! -e "$NGINX_SITE" ] || die "$NGINX_SITE already exists; see the runbook's recovery section"
help_text="$("$INSTALL_ROOT/gateway" --help 2>&1 || true)"
grep -q -- "-instance" <<<"$help_text" \
  || die "the installed gateway predates blue/green instance ownership; deploy a newer release first"
legacy_pid="$(systemctl show --property=MainPID --value "$LEGACY_UNIT")"
[ "${legacy_pid:-0}" -gt 0 ] || die "cannot read the legacy gateway's main PID"
tr '\0' '\n' <"/proc/$legacy_pid/environ" | grep -qx "MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS=360" \
  || die "the running legacy gateway lacks the 360 s shutdown drain; install the current unit and restart it first"
[ "$(systemctl show --property=TimeoutStopUSec --value "$LEGACY_UNIT")" != "45s" ] \
  || die "$LEGACY_UNIT still stops after 45 s; install the current unit first"
nginx_config="$(nginx -T 2>/dev/null || true)"
[ -n "$nginx_config" ] || die "nginx -T failed"
if grep -Eq '^[[:space:]]*worker_shutdown_timeout' <<<"$nginx_config"; then
  die "nginx sets worker_shutdown_timeout; a reload would cut in-flight streams"
fi
legacy_version="$(curl -fsS --max-time 5 http://127.0.0.1:9443/healthz | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["version"])')"
[[ "$legacy_version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "could not read the legacy gateway version"

say "legacy gateway $legacy_version (pid $legacy_pid) -> $UNIT on $LISTEN; journal $JOURNAL_DIR"
if [ "$DRY_RUN" -eq 1 ]; then
  say "dry run: preconditions hold; nothing changed"
  exit 0
fi

wait_until() {
  local seconds="$1"; shift
  local deadline=$((SECONDS + seconds))
  until "$@"; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 1
  done
}
color_serves() {
  curl -fsS --max-time 2 "http://$LISTEN/healthz" 2>/dev/null | grep -q "\"version\":\"$legacy_version\""
}
port_free() { ! ss -ltnH "sport = :9443" | grep -q .; }
stable_serves() {
  curl -fsS --max-time 2 http://127.0.0.1:9443/healthz 2>/dev/null | grep -q "\"version\":\"$legacy_version\""
}
# Exited, not merely stopping: is-active already fails while it drains.
legacy_exited() {
  [ "$(systemctl show --property=ActiveState --value "$LEGACY_UNIT")" != "deactivating" ] &&
    [ "$(systemctl show --property=MainPID --value "$LEGACY_UNIT")" = "0" ] &&
    ! kill -0 "$legacy_pid" 2>/dev/null
}

# --- 1. first color next to the legacy unit ------------------------------
install -m 0644 "$DIST/macprovider-gateway@.service" /etc/systemd/system/macprovider-gateway@.service
printf 'MACPROVIDER_GATEWAY_LISTEN=%s\n' "$LISTEN" >"$ENV_DIR/gateway-${COLOR}.env.tmp"
chmod 0644 "$ENV_DIR/gateway-${COLOR}.env.tmp"
mv -f "$ENV_DIR/gateway-${COLOR}.env.tmp" "$ENV_DIR/gateway-${COLOR}.env"
install -m 0755 -o root -g root "$INSTALL_ROOT/gateway" "$INSTALL_ROOT/gateway-${COLOR}"
systemctl daemon-reload
systemctl start "$UNIT"
wait_until 60 color_serves || die "$UNIT did not serve $legacy_version on $LISTEN; legacy still serves. Abort: systemctl stop $UNIT"
say "$UNIT serves $legacy_version"
# From here a reboot boots the color, not the legacy unit; the upstream file
# and the loopback site exist so nginx owns 127.0.0.1:9443 after a reboot.
systemctl enable "$UNIT"
systemctl disable "$LEGACY_UNIT"
install -d -m 0755 /etc/nginx/macprovider
printf '# Managed by malibu-station-update: the active blue/green gateway color.\n# active=%s\nserver %s;\n' \
  "$COLOR" "$LISTEN" >"$UPSTREAM.tmp"
chmod 0644 "$UPSTREAM.tmp"
mv -f "$UPSTREAM.tmp" "$UPSTREAM"
install -m 0644 "$DIST/nginx-gateway-bluegreen.conf" "$NGINX_SITE"
if ! nginx -t -q; then
  rm -f "$NGINX_SITE" "$UPSTREAM"
  systemctl enable "$LEGACY_UNIT"
  systemctl disable "$UNIT"
  die "nginx rejected the loopback listener; removed it. Legacy still serves. Abort: systemctl stop $UNIT"
fi

# --- 2. hand 127.0.0.1:9443 from the legacy unit to nginx ----------------
systemctl stop --no-block "$LEGACY_UNIT"
wait_until 30 port_free || die "127.0.0.1:9443 is still bound 30 s after stopping $LEGACY_UNIT; investigate now"
systemctl reload nginx.service || die "nginx reload failed with 127.0.0.1:9443 free; investigate now (the color serves on $LISTEN)"
wait_until 30 stable_serves || die "127.0.0.1:9443 does not answer through nginx; investigate now"
say "127.0.0.1:9443 now serves $UNIT through nginx"

# --- 3. retire the legacy instance after it exits ------------------------
wait_until 420 legacy_exited || die "$LEGACY_UNIT is still draining after 420 s; rerun with the runbook's step-3 commands once it exits"
# The marker is written as the journal's owner, never by root inside a
# directory the service user can write.
setpriv --reuid="$SERVICE_USER" --regid="$SERVICE_USER" --init-groups -- \
  python3 -I - "$JOURNAL_DIR" <<'PY'
import datetime, os, sys
directory = sys.argv[1]
fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
temp = ".retired.tmp"
try:
    os.unlink(temp, dir_fd=fd)
except FileNotFoundError:
    pass
out = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=fd)
stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
os.write(out, (stamp + "\n").encode())
os.fsync(out)
os.close(out)
os.rename(temp, ".retired", src_dir_fd=fd, dst_dir_fd=fd)
os.fsync(fd)
PY
mv -f "$LEGACY_UNIT_FILE" "$LEGACY_UNIT_FILE.retired"
systemctl daemon-reload
systemctl mask "$LEGACY_UNIT"
say "legacy journal retired; $LEGACY_UNIT masked (its unit file kept as $LEGACY_UNIT_FILE.retired)"

# --- 4. hand the layout to the updater -----------------------------------
install -d -m 0700 "$STATE_ROOT"
printf '{"active": "%s", "schema_version": 1}\n' "$COLOR" >"$STATE_ROOT/gateway-color.json.tmp"
chmod 0600 "$STATE_ROOT/gateway-color.json.tmp"
mv -f "$STATE_ROOT/gateway-color.json.tmp" "$STATE_ROOT/gateway-color.json"
say "done. Set PEARL_UPDATER_GATEWAY_LAYOUT=bluegreen and both PEARL_UPDATER_GATEWAY_*_LISTEN keys in the updater config, then run --plan."
