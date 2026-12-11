#!/usr/bin/env bash
# migrate-pearl-to-station.sh — One-shot, zero-downtime VPS cutover from legacy
# macprovider-pearl-updater (Augustas11/macprovider) to malibu-station-updater
# (MalibuAI/malibu-core).
#
# Defaults to --dry-run. Pass --apply to mutate the remote host.
# Never restarts running coordinator or gateway services.
#
# Usage:
#   ops/station-updater/migrate-pearl-to-station.sh --ssh root@<station-host> [--ssh-key PATH] [--dry-run | --apply]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SSH_TARGET="${STATION_SSH:-}"
SSH_KEY="${STATION_SSH_KEY:-}"
MODE="dry-run"

usage() {
  sed -n '2,12p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

die() {
  printf '[migrate-pearl-to-station] ERROR: %s\n' "$*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --ssh)
      [[ $# -ge 2 ]] || die "--ssh requires an argument (e.g. root@<station-host>)"
      SSH_TARGET="$2"
      shift 2
      ;;
    --ssh-key)
      [[ $# -ge 2 ]] || die "--ssh-key requires a path"
      SSH_KEY="$2"
      shift 2
      ;;
    --dry-run)
      MODE="dry-run"
      shift
      ;;
    --apply)
      MODE="apply"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown argument: $1"
      ;;
  esac
done

[[ -n "$SSH_TARGET" ]] || die "set --ssh root@<station-host> or STATION_SSH"

REQUIRED_FILES=(
  malibu-station-update
  malibu-station-update-gate
  malibu-station-updater-alert
  malibu-station-updater.service
  malibu-station-updater.timer
  malibu-station-updater-reconcile.service
  malibu-station-updater-alert@.service
  malibu-station-updater-transaction-gate.conf
  release-signing-public.pem
)
for f in "${REQUIRED_FILES[@]}"; do
  [[ -f "$SCRIPT_DIR/$f" ]] || die "missing required file: $SCRIPT_DIR/$f"
done

grep -qF 'PINNED_REPOSITORY = "MalibuAI/malibu-core"' "$SCRIPT_DIR/malibu-station-update" ||
  die "malibu-station-update must pin PINNED_REPOSITORY = \"MalibuAI/malibu-core\""

SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10)
if [[ -n "$SSH_KEY" ]]; then
  SSH_OPTS+=(-i "$SSH_KEY")
fi

if [[ "$MODE" == "dry-run" ]]; then
  cat <<EOF
[dry-run] Would migrate Malibu Station VPS ($SSH_TARGET) without restarting coordinator/gateway:
  1. Upload ${#REQUIRED_FILES[@]} verified updater/unit files from $SCRIPT_DIR
  2. Install /usr/local/sbin/{malibu-station-update,malibu-station-update-gate,malibu-station-updater-alert}
  3. Install /usr/local/share/malibu-station/release-signing-public.pem
  4. Install /etc/systemd/system/malibu-station-updater.{service,timer}, reconcile & alert units
  5. Preserve /etc/macprovider/pearl-updater.conf -> /etc/macprovider/station-updater.conf (if present)
  6. Stop & disable legacy macprovider-pearl-updater.timer (leaving coordinator & gateway untouched)
  7. Reload systemd and enable/start malibu-station-updater.timer (pinned to MalibuAI/malibu-core)
Re-run with --apply to execute.
EOF
  exit 0
fi

STAGE_DIR="$(ssh "${SSH_OPTS[@]}" "$SSH_TARGET" 'mktemp -d /tmp/malibu-station-cutover.XXXXXXXX')"
cleanup() {
  ssh "${SSH_OPTS[@]}" "$SSH_TARGET" "rm -rf '$STAGE_DIR'" >/dev/null 2>&1 || true
}
trap cleanup EXIT

tar -C "$SCRIPT_DIR" -cf - "${REQUIRED_FILES[@]}" |
  ssh "${SSH_OPTS[@]}" "$SSH_TARGET" "tar -xf - -C '$STAGE_DIR'"

ssh "${SSH_OPTS[@]}" "$SSH_TARGET" "STAGE_DIR='$STAGE_DIR' bash -se" <<'REMOTE'
set -euo pipefail

install -d -m 0755 /usr/local/sbin /usr/local/share/macprovider /etc/macprovider
install -d -m 0750 /var/lib/malibu-station-updater

# Preserve legacy state/config if present so version tracking and pins carry over cleanly
if [[ -f /etc/macprovider/pearl-updater.conf && ! -e /etc/macprovider/station-updater.conf ]]; then
  cp -a /etc/macprovider/pearl-updater.conf /etc/macprovider/station-updater.conf
fi
if [[ -f /etc/macprovider/pearl-updater.revoked && ! -e /etc/macprovider/station-updater.revoked ]]; then
  cp -a /etc/macprovider/pearl-updater.revoked /etc/macprovider/station-updater.revoked
fi
if [[ -d /var/lib/macprovider-pearl-updater && -z "$(ls -A /var/lib/malibu-station-updater 2>/dev/null || true)" ]]; then
  cp -a /var/lib/macprovider-pearl-updater/. /var/lib/malibu-station-updater/
fi

install -m 0755 "$STAGE_DIR/malibu-station-update" /usr/local/sbin/malibu-station-update
install -m 0755 "$STAGE_DIR/malibu-station-update-gate" /usr/local/sbin/malibu-station-update-gate
install -m 0755 "$STAGE_DIR/malibu-station-updater-alert" /usr/local/sbin/malibu-station-updater-alert
install -d -m 0755 /usr/local/share/malibu-station
install -m 0644 "$STAGE_DIR/release-signing-public.pem" /usr/local/share/malibu-station/release-signing-public.pem

install -m 0644 "$STAGE_DIR/malibu-station-updater.service" /etc/systemd/system/malibu-station-updater.service
install -m 0644 "$STAGE_DIR/malibu-station-updater.timer" /etc/systemd/system/malibu-station-updater.timer
install -m 0644 "$STAGE_DIR/malibu-station-updater-reconcile.service" /etc/systemd/system/malibu-station-updater-reconcile.service
install -m 0644 "$STAGE_DIR/malibu-station-updater-alert@.service" /etc/systemd/system/malibu-station-updater-alert@.service

# Disable legacy pearl updater timer and reconcile unit without touching running coordinator/gateway
systemctl disable --now macprovider-pearl-updater.timer macprovider-pearl-updater-reconcile.service >/dev/null 2>&1 || true
systemctl daemon-reload
systemctl enable --now malibu-station-updater.timer

echo "=== Cutover complete (coordinator & gateway untouched) ==="
systemctl is-active malibu-station-updater.timer
grep -n 'PINNED_REPOSITORY' /usr/local/sbin/malibu-station-update | head -n 1
echo "Rollback if needed: systemctl disable --now malibu-station-updater.timer && systemctl enable --now macprovider-pearl-updater.timer"
REMOTE
