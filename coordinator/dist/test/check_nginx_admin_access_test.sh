#!/usr/bin/env bash
# Source allow-lists on the coordinator site: /admin/ (operators) and
# /v1/enroll + /scep (device enrollment); rate limit on /admin/ and /poolz.
#
# Static guards run always. The behavior checks run a real nginx in docker
# with the two location blocks taken from the committed vhost and a stub
# upstream; they skip when docker is unavailable (CI runs them in the
# coordinator-dist job).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
config="$root/dist/nginx-coordinator.malibu.tech.conf"
shared="$root/dist/nginx-snippets/stats-shared.conf"

fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }

# --- static guards ---------------------------------------------------------

test "$(grep -cE '^[[:space:]]*location = /poolz[[:space:]]*[{]' "$config")" -eq 1 \
  || fail "expected exactly one /poolz location"
test "$(grep -cE '^[[:space:]]*location \^~ /admin/[[:space:]]*[{]' "$config")" -eq 1 \
  || fail "expected exactly one '^~ /admin/' location"
# No other location may name an operator path.
others="$(grep -nE '^[[:space:]]*location[^{]*(/admin|/poolz)' "$config" \
  | grep -vE 'location = /poolz[[:space:]]*[{]|location \^~ /admin/[[:space:]]*[{]' || true)"
test -z "$others" || fail "unexpected operator-path location: $others"

block() {
  awk -v start="$1" '
    index($0, start) { on = 1 }
    on { print }
    on && /^    }/ { exit }
  ' "$config"
}

for start in 'location = /poolz {' 'location ^~ /admin/ {'; do
  b="$(block "$start")"
  test -n "$b" || fail "block not found: $start"
  if grep -qE '^[[:space:]]*(allow |satisfy )' <<<"$b"; then
    fail "$start: no inline allow or satisfy; addresses live in the allow directory"
  fi
  grep -q 'limit_req zone=coordinator_admin_rate ' <<<"$b" || fail "$start: rate limit missing"
  grep -q 'limit_req_status 429;' <<<"$b" || fail "$start: limit_req_status missing"
  grep -q 'proxy_pass http://127.0.0.1:8444' <<<"$b" || fail "$start: upstream changed"
done

b="$(block 'location ^~ /admin/ {')"
inc_line="$(grep -n 'include /etc/nginx/coordinator-admin-allow.d/\*.conf;' <<<"$b" | cut -d: -f1)"
deny_line="$(grep -n '^[[:space:]]*deny all;' <<<"$b" | cut -d: -f1)"
test -n "$inc_line" && test -n "$deny_line" || fail "/admin/: allow include and deny all are required"
test "$inc_line" -lt "$deny_line" || fail "/admin/: allow include must precede deny all"
test "$(grep -c '^[[:space:]]*deny all;' <<<"$b")" -eq 1 || fail "/admin/: one deny all"

# Enrollment profile and certificate paths: same allow-list pattern, own
# directory. /mdm/ carries no source rule (enrolled devices check in there).
for start in 'location = /v1/enroll {' 'location = /scep {' 'location ^~ /scep/ {'; do
  b="$(block "$start")"
  test -n "$b" || fail "block not found: $start"
  inc_line="$(grep -n 'include /etc/nginx/coordinator-enroll-allow.d/\*.conf;' <<<"$b" | cut -d: -f1)"
  deny_line="$(grep -n '^[[:space:]]*deny all;' <<<"$b" | cut -d: -f1)"
  test -n "$inc_line" && test -n "$deny_line" || fail "$start: allow include and deny all are required"
  test "$inc_line" -lt "$deny_line" || fail "$start: allow include must precede deny all"
  test "$(grep -c '^[[:space:]]*deny all;' <<<"$b")" -eq 1 || fail "$start: one deny all"
  if grep -qE '^[[:space:]]*(allow |satisfy )' <<<"$b"; then
    fail "$start: no inline allow or satisfy; addresses live in the allow directory"
  fi
done
others="$(grep -nE '^[[:space:]]*location[^{]*(/scep|/v1/enroll)' "$config" \
  | grep -vE 'location = /v1/enroll[[:space:]]*[{]|location = /scep[[:space:]]*[{]|location \^~ /scep/[[:space:]]*[{]' || true)"
test -z "$others" || fail "unexpected enrollment-path location: $others"
if grep -q 'coordinator-enroll-allow.d\|deny all' <<<"$(block 'location /mdm/ {')"; then
  fail "/mdm/ must stay reachable for enrolled devices"
fi

test "$(grep -c 'zone=coordinator_admin_rate:' "$shared")" -eq 1 \
  || fail "coordinator_admin_rate zone must be declared once in stats-shared.conf"
ok "static guards"

# --- behavior (docker) -----------------------------------------------------

if ! command -v docker >/dev/null 2>&1; then
  echo "SKIP: docker not available locally; CI runs the behavior checks"
  exit 0
fi
if ! docker info >/dev/null 2>&1; then
  echo "SKIP: docker daemon not reachable; CI runs the behavior checks"
  exit 0
fi

NGINX_IMAGE="nginx:1.27-alpine"
TMP="$(mktemp -d)"
CID=""
cleanup() {
  if [ -n "$CID" ]; then docker rm -f "$CID" >/dev/null 2>&1 || true; fi
  rm -rf "$TMP"
}
trap cleanup EXIT

mkdir -p "$TMP/allow.d" "$TMP/enroll.d"
{
  echo 'events {}'
  echo 'http {'
  grep 'zone=coordinator_admin_rate:' "$shared"
  # Declared outside this directory on the station; the test only needs it to exist.
  echo '  limit_req_zone $binary_remote_addr zone=ws_provider_rate:1m rate=10r/m;'
  echo '  server {'
  echo '    listen 127.0.0.1:8443;'
  echo '    listen 127.0.0.1:8080;'
  echo '    location / { return 200 "upstream $request_uri\n"; }'
  echo '  }'
  echo '  server {'
  echo '    listen 127.0.0.1:8444;'
  echo '    location / { return 200 "upstream $request_uri\n"; }'
  echo '  }'
  echo '  server {'
  echo '    listen 18080;'
  block 'location = /poolz {'
  block 'location ^~ /admin/ {'
  block 'location = /v1/enroll {'
  block 'location = /scep {'
  block 'location ^~ /scep/ {'
  echo '    location / { return 404; }'
  echo '  }'
  echo '}'
} > "$TMP/nginx.conf"

MOUNT_ALLOW=1
start_nginx() {
  if [ -n "$CID" ]; then docker rm -f "$CID" >/dev/null 2>&1 || true; fi
  if [ "$MOUNT_ALLOW" = 1 ]; then
    CID="$(docker run -d \
      -v "$TMP/nginx.conf:/etc/nginx/nginx.conf:ro" \
      -v "$TMP/allow.d:/etc/nginx/coordinator-admin-allow.d:ro" \
      -v "$TMP/enroll.d:/etc/nginx/coordinator-enroll-allow.d:ro" \
      "$NGINX_IMAGE")"
  else
    CID="$(docker run -d -v "$TMP/nginx.conf:/etc/nginx/nginx.conf:ro" "$NGINX_IMAGE")"
  fi
  for _ in $(seq 1 50); do
    if [ "$(status /none 2>/dev/null || true)" = "404" ]; then return 0; fi
    sleep 0.2
  done
  docker logs "$CID" >&2 || true
  fail "nginx did not start"
}

status() {
  docker exec "$CID" sh -c "wget -S -O /dev/null 'http://127.0.0.1:18080$1' 2>&1 | awk '/^  HTTP\\//{print \$2; exit}'"
}

enroll_paths="/v1/enroll /scep /scep?operation=GetCACert /scep/x //v1/enroll /v1/x/%2e%2e/enroll"
admin_paths="/admin/ /admin/metrics /admin/explorer/ /admin/explorer/js/dashboard.js /admin//partners /admin/%2e%2e/admin/metrics /admin/x/%2e%2e/%2e%2e/admin/metrics /admin/ledger/summary?x=1"

# Allow directory absent (first deploy) and present but empty: /admin/ is
# refused, /poolz is forwarded.
for MOUNT_ALLOW in 0 1; do
  start_nginx
  for p in $admin_paths; do
    s="$(status "$p")"
    test "$s" = "403" || fail "no allow entries (mount=$MOUNT_ALLOW): $p answered $s, want 403"
  done
  for p in $enroll_paths; do
    s="$(status "$p")"
    test "$s" = "403" || fail "no allow entries (mount=$MOUNT_ALLOW): $p answered $s, want 403"
  done
  s="$(status /poolz)"
  test "$s" = "200" || fail "no allow entries (mount=$MOUNT_ALLOW): /poolz answered $s, want 200"
done
ok "no allow entries: /admin/, /v1/enroll and /scep refused, /poolz forwarded"

# A listed source is proxied.
echo 'allow 127.0.0.1;' > "$TMP/allow.d/operators.conf"
start_nginx
for p in /poolz /admin/metrics /admin/explorer/; do
  s="$(status "$p")"
  test "$s" = "200" || fail "listed source: $p answered $s, want 200"
done
s="$(status /v1/enroll)"
test "$s" = "403" || fail "operator allow entry opened /v1/enroll ($s); the two directories are separate"
ok "listed source is proxied"

# An enrollment allow entry opens the enrollment paths and not /admin/.
rm -f "$TMP/allow.d/operators.conf"
echo 'allow 127.0.0.1;' > "$TMP/enroll.d/device.conf"
start_nginx
for p in /v1/enroll /scep '/scep?operation=GetCACert' /scep/x; do
  s="$(status "$p")"
  test "$s" = "200" || fail "listed enrollment source: $p answered $s, want 200"
done
s="$(status /admin/metrics)"
test "$s" = "403" || fail "enrollment allow entry opened /admin/ ($s)"
rm -f "$TMP/enroll.d/device.conf"
echo 'allow 127.0.0.1;' > "$TMP/allow.d/operators.conf"
start_nginx
ok "enrollment allow entry opens only the enrollment paths"

# Requests are rate limited (burst 60, then 429).
codes="$(docker exec "$CID" sh -c 'i=0; while [ $i -lt 90 ]; do wget -S -O /dev/null http://127.0.0.1:18080/admin/metrics 2>&1 | awk "/^  HTTP\\//{print \$2; exit}"; i=$((i+1)); done')"
grep -q '^429$' <<<"$codes" || fail "listed source was never rate limited in 90 quick requests"
ok "listed source is rate limited"

# A file that lists a different source does not open the paths.
echo 'allow 192.0.2.10;' > "$TMP/allow.d/operators.conf"
start_nginx
s="$(status /admin/metrics)"
test "$s" = "403" || fail "unlisted source answered $s, want 403"
ok "unlisted source is refused"

echo "nginx operator-path access checks passed"
