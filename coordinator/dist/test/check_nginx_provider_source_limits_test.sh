#!/usr/bin/env bash
# Per-source limits on provider routes: the $provider_source_key map in
# stats-shared.conf (IPv4 address, IPv6 /64 prefix) and the rate limit on
# /v1/provider/malibu-accrual, on the coordinator and the portal site.
#
# Static guards run always. The behavior check runs a real nginx in docker
# with the map and zone taken from the committed snippet; it skips when docker
# is unavailable (CI runs it).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
config="$root/dist/nginx-coordinator.malibu.tech.conf"
shared="$root/dist/nginx-snippets/stats-shared.conf"
portal_dist="$root/../frontdoor/provider-portal/dist"
portal="$portal_dist/nginx-portal.malibu.tech.conf"
portal_shared="$portal_dist/nginx-snippets/portal-shared.conf"

fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }

# --- static guards ---------------------------------------------------------

map_block="$(awk '/^map \$binary_remote_addr \$provider_source_key \{/{on=1} on{print} on&&/^\}/{exit}' "$shared")"
test -n "$map_block" || fail "provider_source_key map missing from stats-shared.conf"
grep -qE '^[[:space:]]*default \$binary_remote_addr;' <<<"$map_block" \
  || fail "provider_source_key must default to the client address (an empty key is not counted)"
grep -qF '"~^(?s)(?<provider_source_net64>.{8}).{8}$" $provider_source_net64;' <<<"$map_block" \
  || fail "provider_source_key must map a 16-byte address to its first 8 bytes"
if grep -qE '""' <<<"$map_block"; then fail "provider_source_key must never be empty"; fi

test "$(grep -c 'zone=malibu_accrual_rate:' "$shared")" -eq 1 \
  || fail "malibu_accrual_rate zone must be declared once in stats-shared.conf"
zone_line="$(grep -E '^limit_req_zone \$provider_source_key zone=malibu_accrual_rate:10m rate=120r/m;' "$shared" || true)"
test -n "$zone_line" || fail "malibu_accrual_rate zone declaration changed"

test "$(grep -cE '^[[:space:]]*location = /v1/provider/malibu-accrual[[:space:]]*[{]' "$config")" -eq 1 \
  || fail "expected exactly one accrual location"
accrual="$(awk '/location = \/v1\/provider\/malibu-accrual \{/{on=1} on{print} on&&/^    \}/{exit}' "$config")"
grep -q 'limit_req zone=malibu_accrual_rate burst=60 nodelay;' <<<"$accrual" || fail "accrual rate limit missing"
grep -q 'limit_req_status 429;' <<<"$accrual" || fail "accrual limit_req_status missing"

test "$(grep -cE '^limit_req_zone \$portal_source_key zone=portal_malibu_accrual_rate:10m rate=120r/m;' "$portal_shared")" -eq 1 \
  || fail "portal_malibu_accrual_rate zone must be declared once in portal-shared.conf"
portal_map="$(awk '/^map \$binary_remote_addr \$portal_source_key \{/{on=1} on{print} on&&/^\}/{exit}' "$portal_shared")"
test "$(sed 's/portal_source/provider_source/g' <<<"$portal_map")" = "$map_block" \
  || fail "portal_source_key must follow the same rule as provider_source_key"
test "$(grep -cE '^[[:space:]]*location = /v1/provider/malibu-accrual[[:space:]]*[{]' "$portal")" -eq 1 \
  || fail "expected exactly one portal accrual location"
portal_accrual="$(awk '/location = \/v1\/provider\/malibu-accrual \{/{on=1} on{print} on&&/^    \}/{exit}' "$portal")"
grep -q 'limit_req zone=portal_malibu_accrual_rate burst=60 nodelay;' <<<"$portal_accrual" || fail "portal accrual rate limit missing"
grep -q 'limit_req_status 429;' <<<"$portal_accrual" || fail "portal accrual limit_req_status missing"

# The provider websocket zones are declared in the host's http context. A
# second declaration here would make `nginx -t` fail.
if grep -rnE '^[[:space:]]*limit_(req|conn)_zone[^#]*zone=ws_provider_(rate|conn):' "$root/dist" --include='*.conf'; then
  fail "ws_provider_* zones are declared on the host, not in this directory"
fi
for route in '/ws/provider' '/v2/provider'; do
  b="$(awk -v s="location = $route {" 'index($0,s){on=1} on{print} on&&/^    \}/{exit}' "$config")"
  grep -q 'limit_req zone=ws_provider_rate ' <<<"$b" || fail "$route: rate limit missing"
  grep -q 'limit_conn ws_provider_conn ' <<<"$b" || fail "$route: connection limit missing"
done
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

# The test client sets its address with X-Test-Addr. One request per minute
# and no burst, so a second request on the same key is refused.
{
  echo 'events {}'
  echo 'http {'
  echo '  set_real_ip_from 127.0.0.1;'
  echo '  real_ip_header X-Test-Addr;'
  echo "$map_block"
  sed 's|rate=120r/m|rate=1r/m|' <<<"$zone_line"
  echo '  server {'
  echo '    listen 18080;'
  echo '    location = /limited { limit_req zone=malibu_accrual_rate; limit_req_status 429; proxy_pass http://127.0.0.1:18080/ok; }'
  echo '    location / { return 200 "ok\n"; }'
  echo '  }'
  echo '}'
} > "$TMP/nginx.conf"

CID="$(docker run -d -v "$TMP/nginx.conf:/etc/nginx/nginx.conf:ro" "$NGINX_IMAGE")"
status() {
  docker exec "$CID" sh -c "wget -S -O /dev/null --header 'X-Test-Addr: $1' 'http://127.0.0.1:18080$2' 2>&1 | awk '/^  HTTP\\//{print \$2; exit}'"
}
started=0
for _ in $(seq 1 50); do
  if [ "$(status 192.0.2.254 /ok 2>/dev/null || true)" = "200" ]; then started=1; break; fi
  sleep 0.2
done
[ "$started" = 1 ] || { docker logs "$CID" >&2 || true; fail "nginx did not start"; }

expect() {
  s="$(status "$1" /limited)"
  test "$s" = "$2" || fail "$1 answered $s, want $2 ($3)"
}
expect 192.0.2.1 200 "first IPv4"
expect 192.0.2.1 429 "same IPv4"
expect 192.0.2.2 200 "another IPv4"
expect 2001:db8::1 200 "first address of 2001:db8:0:0::/64"
expect 2001:db8::ffff:1:2:a 429 "same /64, other compressed form"
expect 2001:db8:0:1::1 200 "next /64"
expect 2001:db8:0:1:2:3:4:5 429 "same /64, uncompressed"
expect 2001:db8:a0a:a0a::5 200 "prefix with newline bytes"
expect 2001:db8:a0a:a0a:a0a:a0a:a0a:a0a 429 "same /64, newline bytes"
ok "IPv4 counted per address, IPv6 per /64"
