#!/usr/bin/env bash
# Runs the deploy's "retire stale conf.d stats snippets" block (between the
# BEGIN/END retire-stale-confd-snippets markers) against a fake nginx and a
# temporary /etc/nginx, for each form an include of an old conf.d copy can take.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
DEPLOY="$HERE/../deploy-station-vps.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# Extract the block as the remote shell receives it: undo the local
# double-quote escapes, point /etc/nginx and the staging dir into $TMP.
python3 - "$DEPLOY" "$TMP" > "$TMP/block.sh" <<'PY'
import re, sys
src, tmp = sys.argv[1], sys.argv[2]
s = open(src).read()
b = s.index("# BEGIN retire-stale-confd-snippets")
e = s.index("# END retire-stale-confd-snippets")
block = s[b:e]
# Every remote variable must be escaped (\$); a bare $ other than the
# staging dir would be expanded on the deploying side instead.
code = "\n".join(l for l in block.splitlines() if not l.lstrip().startswith("#"))
bare = [m.group(0) for m in re.finditer(r'(?<!\\)\$[A-Za-z_({]\w*', code) if m.group(0) != "$DEPLOY_TMP"]
if bare:
    sys.exit("unescaped remote variable(s) in the retire block: " + " ".join(sorted(set(bare))))
block = re.sub(r'\\([$"\\`])', r'\1', block)
block = block.replace("$DEPLOY_TMP", tmp + "/staging")
block = block.replace("/etc/nginx/conf.d/$", tmp + "/root/etc/nginx/conf.d/$")
assert "(/etc/nginx/)?" in block, "include regex changed"
block = block.replace("install -o root -g root ", "install ")
print(block)
PY
grep -q 'nginx -T' "$TMP/block.sh" || fail "retire block not found in the deploy script"

mkdir -p "$TMP/bin" "$TMP/staging"
cat > "$TMP/bin/nginx" <<'SH'
#!/bin/sh
case "$1" in
  -T) [ -e "$FAKE/dump_fail" ] && exit 1; cat "$FAKE/dump"; exit 0 ;;
  -t) for f in ${REQUIRE:-}; do [ -e "$FAKE/root/etc/nginx/conf.d/$f" ] || exit 1; done; exit 0 ;;
esac
exit 2
SH
chmod +x "$TMP/bin/nginx"
for f in cors-429 stats-proxy-public stats-proxy-partner; do
  echo "# fresh $f" > "$TMP/staging/nginx-$f.conf"
done
mv "$TMP/staging/nginx-cors-429.conf" "$TMP/staging/nginx-stats-cors-429.conf"

STALE="cors-429.conf stats-proxy-public.conf stats-proxy-partner.conf"

# run <name> <dump text|FAIL> <expected kept files> [REQUIRE files for nginx -t]
run() {
  local name="$1" dump="$2" expect="$3" require="${4:-}"
  rm -rf "$TMP/root" "$TMP/dump" "$TMP/dump_fail"
  mkdir -p "$TMP/root/etc/nginx/conf.d"
  for f in $STALE; do echo "# old $f" > "$TMP/root/etc/nginx/conf.d/$f"; done
  if [ "$dump" = FAIL ]; then : > "$TMP/dump_fail"; else printf '%s\n' "$dump" > "$TMP/dump"; fi
  (cd "$TMP" && FAKE="$TMP" REQUIRE="$require" PATH="$TMP/bin:$PATH" bash -e "$TMP/block.sh") 2>/dev/null ||
    fail "$name: block exited non-zero"
  local got=""
  for f in $STALE; do
    if [ -e "$TMP/root/etc/nginx/conf.d/$f" ]; then
      got="$got $f"
      grep -q '^# fresh' "$TMP/root/etc/nginx/conf.d/$f" || fail "$name: kept $f was not refreshed from this deploy"
    fi
  done
  [ "$got" = "$expect" ] || fail "$name: kept [${got# }], expected [${expect# }]"
  echo "ok: $name"
}

STOCK='http {
    include /etc/nginx/conf.d/*.conf;
    include /etc/nginx/sites-enabled/*;
}'

run "no remaining include: all retired" "$STOCK" ""
run "stock conf.d/*.conf alone never keeps a copy" 'include conf.d/*.conf;' ""
run "absolute include keeps that copy" "$STOCK
        include /etc/nginx/conf.d/stats-proxy-partner.conf;" " stats-proxy-partner.conf"
run "double-quoted include with trailing comment" "$STOCK
        include \"/etc/nginx/conf.d/stats-proxy-public.conf\"; # host-local" " stats-proxy-public.conf"
run "single-quoted relative include" "$STOCK
	include 'conf.d/cors-429.conf' ;" " cors-429.conf"
run "glob include keeps every copy it matches" "$STOCK
        include conf.d/stats-*.conf;" " stats-proxy-public.conf stats-proxy-partner.conf"
run "bracket class include keeps the copies it matches" "$STOCK
        include conf.d/stats-proxy-p[a-u]*.conf;" " stats-proxy-public.conf stats-proxy-partner.conf"
run "unbalanced bracket in an include neither errors nor keeps" "$STOCK
        include conf.d/odd[name.conf;" ""
run "commented-out include does not keep" "$STOCK
        # include /etc/nginx/conf.d/stats-proxy-partner.conf;" ""
run "nginx -T failure keeps everything" FAIL " $STALE"
run "nginx -t failure after retiring restores them" "$STOCK" " $STALE" "cors-429.conf"

echo "PASS: deploy retires stale conf.d stats snippets only when nothing includes them"
