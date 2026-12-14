#!/bin/bash
set -euo pipefail

readonly expected_arch="x86_64"
readonly expected_macos_major="15"
readonly expected_bottle_tag="sequoia"
readonly expected_cellar="/usr/local/Cellar"

if [ "$#" -ne 1 ]; then
  echo "usage: $0 /private/var/macprovider-openssl-<name>" >&2
  exit 2
fi

sealed_root="$1"
if [[ ! "$sealed_root" =~ ^/private/var/macprovider-openssl-[A-Za-z0-9._-]+$ ]]; then
  echo "sealed OpenSSL root must be a direct /private/var/macprovider-openssl-* path" >&2
  exit 2
fi

actual_arch="$(uname -m)"
actual_macos_major="$(sw_vers -productVersion | cut -d. -f1)"
if [ "$actual_arch" != "$expected_arch" ] ||
  [ "$actual_macos_major" != "$expected_macos_major" ]; then
  echo "sealed OpenSSL requires the reviewed macos-15 x86_64 runner" >&2
  exit 2
fi

readonly -a brew_env=(
  HOMEBREW_NO_AUTO_UPDATE=1
  HOMEBREW_NO_INSTALL_UPGRADE=1
  HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK=1
)

work="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/reviewed-openssl.XXXXXX")"
trap 'rm -rf "$work"' EXIT
formula_json="$work/openssl-formula.json"
env "${brew_env[@]}" brew info --json=v2 openssl@3 >"$formula_json"

profile_out="$work/reviewed-profile.txt"
python3 - "$formula_json" "$expected_bottle_tag" "$expected_cellar" >"$profile_out" <<'PY'
import json
import pathlib
import sys

metadata_path, expected_tag, expected_cellar = sys.argv[1:]
payload = json.loads(pathlib.Path(metadata_path).read_text(encoding="utf-8"))
formulae = payload.get("formulae")
if not isinstance(formulae, list) or len(formulae) != 1:
    raise SystemExit("reviewed OpenSSL formula metadata must contain one formula")
formula = formulae[0]
if formula.get("full_name") != "openssl@3":
    raise SystemExit(
        f"reviewed OpenSSL formula drifted: expected 'openssl@3', got {formula.get('full_name')!r}"
    )

# Reviewed macos-15-intel profiles:
# - 3.6.3 (runner image 20260824): pinned sequoia bottle.
# - 3.5.10 (runner image 20261207.0896.2+): Homebrew rolled openssl@3 to 3.5 LTS
#   and dropped Intel macOS bottles; verify the pinned upstream source tarball
#   and formula digest and build from source.
PROFILES = {
    "3.6.3": {
        "mode": "bottle",
        "revision": "0",
        "bottle_rebuild": "1",
        "bottle_sha256": "5477285c4ebec45713873ae4002affece39e427c5f1b655c6a3df49c6b90f924",
        "formula_sha256s": (
            "e15cca35502166eb7a93940f3fe489e490b09a7b9e07ba3145d7ec1471bcd8d1",
            "773b90da6562a4018e1b5033b01432500002c4636cdfd35acf68d1a4b457590c",
            "00e19cdcb1b7d99058a8a15f316e5dce2e4b5cd2afee14b272e7f5448624801d",
        ),
    },
    "3.5.10": {
        "mode": "source",
        "revision": "0",
        "source_url": "https://github.com/openssl/openssl/releases/download/openssl-3.5.10/openssl-3.5.10.tar.gz",
        "source_sha256": "809c73022dfbda5dc7c6c6908cb838d59cbbace61c02f4e6b5cbf0b3c456ca03",
        "formula_sha256s": (
            "1568e01171e98bea6e97be109ad4b21f8d60d3da47b317a1e5709a0cd024ff95",
        ),
    },
}

actual_version = formula.get("versions", {}).get("stable")
profile = PROFILES.get(actual_version)
if profile is None:
    raise SystemExit(
        "reviewed OpenSSL version drifted: expected one of "
        f"{sorted(PROFILES)!r}, got {actual_version!r}"
    )

actual_revision = str(formula.get("revision"))
if actual_revision != profile["revision"]:
    raise SystemExit(
        f"reviewed OpenSSL revision drifted: expected {profile['revision']!r}, got {actual_revision!r}"
    )

actual_formula_sha256 = formula.get("ruby_source_checksum", {}).get("sha256")
if actual_formula_sha256 not in profile["formula_sha256s"]:
    raise SystemExit(
        "reviewed OpenSSL formula sha256 drifted: expected one of "
        f"{sorted(profile['formula_sha256s'])!r}, got {actual_formula_sha256!r}"
    )

bottle = formula.get("bottle", {}).get("stable", {})
bottle_files = bottle.get("files", {})
if profile["mode"] == "bottle":
    bottle_file = bottle_files.get(expected_tag, {})
    checks = {
        "bottle rebuild": (str(bottle.get("rebuild")), profile["bottle_rebuild"]),
        "bottle sha256": (bottle_file.get("sha256"), profile["bottle_sha256"]),
        "bottle cellar": (bottle_file.get("cellar"), expected_cellar),
    }
    for label, (actual, expected) in checks.items():
        if actual != expected:
            raise SystemExit(
                f"reviewed OpenSSL {label} drifted: expected {expected!r}, got {actual!r}"
            )
    artifact_sha256 = profile["bottle_sha256"]
else:
    if expected_tag in bottle_files:
        raise SystemExit(
            f"reviewed OpenSSL {actual_version} unexpectedly gained an unreviewed {expected_tag!r} bottle"
        )
    stable_url = formula.get("urls", {}).get("stable", {})
    checks = {
        "source url": (stable_url.get("url"), profile["source_url"]),
        "source sha256": (stable_url.get("checksum"), profile["source_sha256"]),
    }
    for label, (actual, expected) in checks.items():
        if actual != expected:
            raise SystemExit(
                f"reviewed OpenSSL {label} drifted: expected {expected!r}, got {actual!r}"
            )
    artifact_sha256 = profile["source_sha256"]

print(profile["mode"])
print(actual_version)
print(artifact_sha256)
PY

{
  IFS= read -r install_mode
  IFS= read -r expected_openssl_version
  IFS= read -r expected_artifact_sha256
} <"$profile_out"

install_or_reinstall_openssl3() {
  local mode_flag="$1"
  if env "${brew_env[@]}" brew list --versions openssl@3 >/dev/null 2>&1; then
    # brew reinstall has no --skip-link flag and preserves keg.linked? from opt_prefix
    # (Homebrew reinstall/reinstall.rb). Unlinking openssl@3 first (idempotent, exit 0)
    # sets link_keg=false so reinstall runs keg.optlink only and skips /usr/local linking.
    env "${brew_env[@]}" brew unlink --formula openssl@3 >&2
    env "${brew_env[@]}" brew reinstall "$mode_flag" openssl@3 >&2
  else
    # --skip-link skips /usr/local prefix linking while still running keg.optlink
    # (Homebrew formula_installer.rb), so brew --prefix openssl@3 resolves cleanly.
    env "${brew_env[@]}" brew install --skip-link "$mode_flag" openssl@3 >&2
  fi
}

case "$install_mode" in
  bottle)
    env "${brew_env[@]}" brew fetch --force \
      --bottle-tag="$expected_bottle_tag" openssl@3 >&2
    artifact_path="$(
      env "${brew_env[@]}" brew --cache \
        --bottle-tag="$expected_bottle_tag" openssl@3
    )"
    test -f "$artifact_path"
    actual_artifact_sha256="$(shasum -a 256 "$artifact_path" | awk '{print $1}')"
    if [ "$actual_artifact_sha256" != "$expected_artifact_sha256" ]; then
      echo "reviewed OpenSSL bottle digest drifted" >&2
      exit 2
    fi
    install_or_reinstall_openssl3 --force-bottle
    ;;
  source)
    env "${brew_env[@]}" brew fetch --force \
      --build-from-source openssl@3 >&2
    artifact_path="$(
      env "${brew_env[@]}" brew --cache \
        --build-from-source openssl@3
    )"
    test -f "$artifact_path"
    actual_artifact_sha256="$(shasum -a 256 "$artifact_path" | awk '{print $1}')"
    if [ "$actual_artifact_sha256" != "$expected_artifact_sha256" ]; then
      echo "reviewed OpenSSL source tarball digest drifted" >&2
      exit 2
    fi
    # Remove any pre-existing openssl.cnf.dist so make install must regenerate
    # it freshly from the verified source tarball.
    if [ -L /usr/local/etc/openssl@3 ] || [ -L /usr/local/etc/openssl@3/openssl.cnf.dist ]; then
      echo "reviewed OpenSSL config path must not be a symlink" >&2
      exit 2
    fi
    rm -f /usr/local/etc/openssl@3/openssl.cnf.dist
    install_or_reinstall_openssl3 --build-from-source
    ;;
  *)
    echo "unexpected reviewed OpenSSL install mode: $install_mode" >&2
    exit 2
    ;;
esac

source_root="$(cd "$(env "${brew_env[@]}" brew --prefix openssl@3)" && pwd -P)"
expected_source_root="$expected_cellar/openssl@3/$expected_openssl_version"
if [ "$source_root" != "$expected_source_root" ]; then
  echo "reviewed OpenSSL cellar path drifted: $source_root" >&2
  exit 2
fi
if [ "$install_mode" = "bottle" ]; then
  config_file="$source_root/.bottle/etc/openssl@3/openssl.cnf"
else
  # OpenSSL make install writes openssl.cnf.dist freshly from the verified
  # source build; verify it matches apps/openssl.cnf in the verified tarball.
  config_file="/usr/local/etc/openssl@3/openssl.cnf.dist"
  expected_cnf="$work/expected-openssl.cnf"
  tar -xOf "$artifact_path" \
    "openssl-$expected_openssl_version/apps/openssl.cnf" >"$expected_cnf"
  test -s "$expected_cnf"
  if ! cmp -s "$config_file" "$expected_cnf"; then
    echo "reviewed OpenSSL source config drifted from verified tarball" >&2
    exit 2
  fi
fi
receipt="$source_root/INSTALL_RECEIPT.json"
python3 - "$receipt" "$expected_openssl_version" "$install_mode" <<'PY'
import json
import pathlib
import sys

receipt_path, expected_version, install_mode = sys.argv[1:]
receipt = json.loads(pathlib.Path(receipt_path).read_text(encoding="utf-8"))
if install_mode == "bottle":
    if receipt.get("poured_from_bottle") is not True:
        raise SystemExit("reviewed OpenSSL was not poured from its pinned bottle")
    if receipt.get("built_as_bottle") is not True:
        raise SystemExit("reviewed OpenSSL receipt does not identify a bottle build")
elif install_mode == "source":
    if receipt.get("poured_from_bottle") is not False:
        raise SystemExit("reviewed OpenSSL source build unexpectedly poured from a bottle")
    if receipt.get("built_as_bottle") is not False:
        raise SystemExit("reviewed OpenSSL source build receipt unexpectedly marks built_as_bottle")
else:
    raise SystemExit(f"unexpected install mode: {install_mode!r}")
actual_version = receipt.get("source", {}).get("versions", {}).get("stable")
if actual_version != expected_version:
    raise SystemExit(
        f"reviewed OpenSSL receipt version drifted: {actual_version!r}"
    )
PY

for reviewed_file in \
  "$source_root/bin/openssl" \
  "$source_root/lib/libssl.3.dylib" \
  "$source_root/lib/libcrypto.3.dylib" \
  "$source_root/lib/ossl-modules/legacy.dylib" \
  "$config_file"; do
  test -f "$reviewed_file"
  test ! -L "$reviewed_file"
done
"$source_root/bin/openssl" version |
  grep -F "OpenSSL $expected_openssl_version " >/dev/null

script_root="$(cd "$(dirname "$0")" && pwd -P)"
wrapper="$sealed_root/openssl"

sudo test ! -e "$sealed_root"
sudo install -d -o root -g wheel -m 0755 \
  "$sealed_root/bin" "$sealed_root/lib/ossl-modules" "$sealed_root/etc"
sudo install -o root -g wheel -m 0555 \
  "$source_root/bin/openssl" "$sealed_root/bin/openssl"
sudo install -o root -g wheel -m 0444 \
  "$source_root/lib/libssl.3.dylib" "$sealed_root/lib/libssl.3.dylib"
sudo install -o root -g wheel -m 0444 \
  "$source_root/lib/libcrypto.3.dylib" "$sealed_root/lib/libcrypto.3.dylib"
sudo install -o root -g wheel -m 0444 \
  "$source_root/lib/ossl-modules/legacy.dylib" \
  "$sealed_root/lib/ossl-modules/legacy.dylib"
sudo install -o root -g wheel -m 0444 \
  "$config_file" "$sealed_root/etc/openssl.cnf"
sudo install -o root -g wheel -m 0555 \
  "$script_root/sealed-release-openssl-wrapper.sh" "$wrapper"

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

"$wrapper" version | grep -E '^OpenSSL 3\.' >/dev/null
printf '%s\n' "$wrapper"
