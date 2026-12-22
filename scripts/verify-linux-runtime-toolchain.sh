#!/usr/bin/env bash
set -euo pipefail

die() {
  printf '[verify-linux-runtime-toolchain] ERROR: %s\n' "$*" >&2
  exit 1
}

if [ "$#" -ne 2 ]; then
  die "usage: $0 SEALED_OPENSSL_BIN OUTPUT_JSON"
fi

sealed_openssl="$1"
output_json="$2"

if [[ ! "$sealed_openssl" =~ ^/var/lib/macprovider-openssl-[A-Za-z0-9._-]+/openssl$ ]]; then
  die "sealed OpenSSL binary must live at /var/lib/macprovider-openssl-*/openssl"
fi
if [ ! -f "$sealed_openssl" ] || [ -L "$sealed_openssl" ] || [ ! -x "$sealed_openssl" ]; then
  die "sealed OpenSSL binary must be a regular non-symlink executable: $sealed_openssl"
fi

if [ "$(uname -s)" != "Linux" ] || [ "$(uname -m)" != "x86_64" ]; then
  die "Linux runtime toolchain requires Linux x86_64"
fi

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
go_mod="$repo_root/coordinator/go.mod"
[ -f "$go_mod" ] || die "coordinator/go.mod not found"

expected_go_version="$(python3 - "$go_mod" <<'PY'
import pathlib
import re
import sys

content = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
match = re.search(r"(?m)^go ([0-9]+\.[0-9]+(?:\.[0-9]+)?)$", content)
if match is None:
    raise SystemExit("coordinator/go.mod lacks a valid Go directive")
print(f"go{match.group(1)}")
PY
)"

actual_go_output="$(cd "$repo_root/coordinator" && GOTOOLCHAIN=local go version)"
expected_go_banner="go version ${expected_go_version} linux/amd64"
if [ "$actual_go_output" != "$expected_go_banner" ]; then
  die "Go toolchain mismatch: expected '$expected_go_banner', got '$actual_go_output'"
fi

openssl_ver="$("$sealed_openssl" version)"
if [[ "$openssl_ver" == *$'\n'* || "$openssl_ver" == *$'\r'* || ! "$openssl_ver" =~ ^OpenSSL\ 3\.[0-9]+\.[0-9]+\ .+ ]]; then
  die "unexpected sealed OpenSSL version: $openssl_ver"
fi

python3 - "$expected_go_version" "$openssl_ver" "$output_json" <<'PY'
import json
import pathlib
import sys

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
        f"Linux runtime toolchain requires ubuntu 24.04, got {fields.get('ID')!r} {fields.get('VERSION_ID')!r}"
    )

go_version, openssl_version, out_path = sys.argv[1:]
payload = {
    "arch": "x86_64",
    "go": {
        "platform": "linux/amd64",
        "version": go_version,
    },
    "openssl": {
        "version": openssl_version,
    },
    "os": "ubuntu-24.04",
    "runner": "ubuntu-24.04",
}
pathlib.Path(out_path).write_text(
    json.dumps(payload, sort_keys=True, separators=(",", ":")) + "\n",
    encoding="utf-8",
)
PY

printf '[verify-linux-runtime-toolchain] ok: ubuntu-24.04 x86_64, %s, %s\n' \
  "$expected_go_version" "$openssl_ver"
