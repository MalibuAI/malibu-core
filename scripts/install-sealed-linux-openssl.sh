#!/bin/bash
set -euo pipefail

if [ "$#" -ne 1 ]; then
  echo "usage: $0 /var/lib/macprovider-openssl-<name>" >&2
  exit 2
fi

sealed_root="$1"
if [[ ! "$sealed_root" =~ ^/var/lib/macprovider-openssl-[A-Za-z0-9._-]+$ ]]; then
  echo "sealed OpenSSL root must be a direct /var/lib/macprovider-openssl-* path" >&2
  exit 2
fi

if [ "$(uname -s)" != "Linux" ] || [ "$(uname -m)" != "x86_64" ]; then
  echo "sealed Linux OpenSSL requires Linux x86_64" >&2
  exit 2
fi

python3 - <<'PY'
import pathlib

os_release = pathlib.Path("/etc/os-release")
if not os_release.is_file():
    raise SystemExit("/etc/os-release is missing")

fields = {}
for raw in os_release.read_text(encoding="utf-8").splitlines():
    line = raw.strip()
    if not line or line.startswith("#") or "=" not in line:
        continue
    key, value = line.split("=", 1)
    if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
        value = value[1:-1]
    fields[key] = value

if fields.get("ID") != "ubuntu" or fields.get("VERSION_ID") != "24.04":
    raise SystemExit(
        f"sealed Linux OpenSSL requires ubuntu 24.04, got {fields.get('ID')!r} {fields.get('VERSION_ID')!r}"
    )
PY

for pkg in openssl libssl3t64:amd64; do
  status="$(dpkg-query -W -f='${Status}\n' "$pkg" 2>/dev/null || true)"
  if [ "$status" != "install ok installed" ]; then
    echo "required package is not installed: $pkg ($status)" >&2
    exit 2
  fi
done

python3 - <<'PY'
import os
import pathlib
import stat

md5_files = (
    pathlib.Path("/var/lib/dpkg/info/openssl.md5sums"),
    pathlib.Path("/var/lib/dpkg/info/libssl3t64:amd64.md5sums"),
)
for path in md5_files:
    meta = path.lstat()
    if stat.S_ISLNK(meta.st_mode) or not stat.S_ISREG(meta.st_mode):
        raise SystemExit(f"dpkg md5sums file must be a regular non-symlink file: {path}")
    if meta.st_uid != 0 or (stat.S_IMODE(meta.st_mode) & 0o022) != 0:
        raise SystemExit(f"dpkg md5sums file is not root-trusted: {path}")
    if meta.st_size == 0:
        raise SystemExit(f"dpkg md5sums file is empty: {path}")

source_files = (
    (pathlib.Path("/usr/bin/openssl"), True),
    (pathlib.Path("/usr/lib/x86_64-linux-gnu/libssl.so.3"), False),
    (pathlib.Path("/usr/lib/x86_64-linux-gnu/libcrypto.so.3"), False),
    (pathlib.Path("/usr/lib/x86_64-linux-gnu/ossl-modules/legacy.so"), False),
    (pathlib.Path("/etc/ssl/openssl.cnf"), False),
)
for path, need_exec in source_files:
    meta = path.lstat()
    if stat.S_ISLNK(meta.st_mode) or not stat.S_ISREG(meta.st_mode):
        raise SystemExit(f"source OpenSSL path must be a regular non-symlink file: {path}")
    if meta.st_uid != 0 or (stat.S_IMODE(meta.st_mode) & 0o022) != 0:
        raise SystemExit(f"source OpenSSL path is not root-trusted: {path}")
    if need_exec and not os.access(path, os.X_OK):
        raise SystemExit(f"source OpenSSL binary is not executable: {path}")
PY

dpkg_rc=0
dpkg_verify="$(dpkg -V openssl libssl3t64:amd64 2>&1)" || dpkg_rc=$?
if [ "$dpkg_rc" -ne 0 ] || [ -n "$dpkg_verify" ]; then
  echo "dpkg verification failed for openssl/libssl3t64:amd64 (rc=$dpkg_rc): $dpkg_verify" >&2
  exit 2
fi

source_ver="$(/usr/bin/openssl version)"
if [[ ! "$source_ver" =~ ^OpenSSL\ 3\.[0-9]+\.[0-9]+\  ]]; then
  echo "unexpected system OpenSSL version: $source_ver" >&2
  exit 2
fi

script_root="$(cd "$(dirname "$0")" && pwd -P)"
wrapper="$sealed_root/openssl"

sudo test ! -e "$sealed_root"
sudo install -d -o root -g root -m 0755 \
  "$sealed_root" "$sealed_root/bin" "$sealed_root/lib/ossl-modules" "$sealed_root/etc"
sudo install -o root -g root -m 0555 \
  /usr/bin/openssl "$sealed_root/bin/openssl"
sudo install -o root -g root -m 0444 \
  /usr/lib/x86_64-linux-gnu/libssl.so.3 "$sealed_root/lib/libssl.so.3"
sudo install -o root -g root -m 0444 \
  /usr/lib/x86_64-linux-gnu/libcrypto.so.3 "$sealed_root/lib/libcrypto.so.3"
sudo install -o root -g root -m 0444 \
  /usr/lib/x86_64-linux-gnu/ossl-modules/legacy.so \
  "$sealed_root/lib/ossl-modules/legacy.so"
sudo install -o root -g root -m 0444 \
  /etc/ssl/openssl.cnf "$sealed_root/etc/openssl.cnf"
sudo install -o root -g root -m 0555 \
  "$script_root/sealed-linux-openssl-wrapper.sh" "$wrapper"

python3 - "$sealed_root" <<'PY'
import pathlib
import stat
import sys

root = pathlib.Path(sys.argv[1])
paths = [root, *root.rglob("*")]
ancestors = [parent for parent in root.parents if parent != pathlib.Path(".")]
for path in [*paths, *ancestors]:
    metadata = path.lstat()
    if stat.S_ISLNK(metadata.st_mode):
        raise SystemExit(f"sealed OpenSSL path must not be a symlink: {path}")
    if metadata.st_uid != 0 or stat.S_IMODE(metadata.st_mode) & 0o022:
        raise SystemExit(f"sealed OpenSSL path is not root-trusted: {path}")
PY

sealed_ver="$("$wrapper" version)"
if [ "$sealed_ver" != "$source_ver" ]; then
  echo "sealed OpenSSL version mismatch: expected '$source_ver', got '$sealed_ver'" >&2
  exit 2
fi
printf '%s\n' "$wrapper"
