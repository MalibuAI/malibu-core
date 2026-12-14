#!/usr/bin/env python3
import hashlib
import json
import pathlib
import re
import sys


def fail(message: str) -> None:
    raise SystemExit(f"build-release-provenance: {message}")


args = sys.argv[1:]
# --signer-toolchain: legacy Go-only release (Pearl runtime) signed on the
# protected macos-15-intel runner records the reviewed signer toolchain, not
# the Swift 6.3 build toolchain, because it compiles no Swift.
# --linux-runtime-toolchain: Go-only Pearl runtime release built and signed on
# the reviewed ubuntu-24.04 x86_64 runner.
toolchain_profile: str | None = None
while args and args[0] in ("--signer-toolchain", "--linux-runtime-toolchain"):
    flag = args.pop(0)
    if toolchain_profile is not None:
        fail("cannot combine multiple toolchain profile flags")
    toolchain_profile = "signer" if flag == "--signer-toolchain" else "linux_runtime"
if toolchain_profile is None:
    toolchain_profile = "build"
if len(args) < 7:
    fail(
        "usage: [--signer-toolchain | --linux-runtime-toolchain] "
        "TAG COMMIT OWNER/REPO PRERELEASE TOOLCHAIN_JSON OUTPUT ASSET..."
    )

tag, commit, repository, prerelease_raw, toolchain_name, output, *asset_names = args
if not re.fullmatch(r"v\d+\.\d+\.\d+", tag):
    fail("invalid tag")
if not re.fullmatch(r"[0-9a-f]{40}", commit):
    fail("invalid commit")
if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repository):
    fail("invalid repository")
if prerelease_raw not in {"true", "false"}:
    fail("invalid prerelease state")
if len(asset_names) != len(set(asset_names)):
    fail("duplicate asset path")

toolchain_path = pathlib.Path(toolchain_name)
if not toolchain_path.is_file() or toolchain_path.is_symlink():
    fail("toolchain record is not a regular file")
toolchain = json.loads(toolchain_path.read_text(encoding="utf-8"))
reviewed_toolchains = {
    "build": {
        "macos_sdk": {
            "path": "/Applications/Xcode_26.6.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX26.5.sdk",
            "version": "26.5",
        },
        "swift": {
            "driver_version": "1.148.6",
            "version": "Apple Swift version 6.3.3 (swiftlang-6.3.3.1.3 clang-2100.1.1.101)",
        },
        "xcode": {
            "build": "17F113",
            "developer_dir": "/Applications/Xcode_26.6.app/Contents/Developer",
            "version": "26.6",
        },
    },
    "signer": {
        "macos_sdk": {
            "path": "/Applications/Xcode_16.4.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX15.5.sdk",
            "version": "15.5",
        },
        "swift": {
            "driver_version": "1.120.5",
            "version": "Apple Swift version 6.1.2 (swiftlang-6.1.2.1.2 clang-1700.0.13.5)",
        },
        "xcode": {
            "build": "16F6",
            "developer_dir": "/Applications/Xcode_16.4.app/Contents/Developer",
            "version": "16.4",
        },
    },
}
def validate_linux_runtime_toolchain(toolchain: object) -> None:
    """Validate the Ubuntu 24.04 Go + OpenSSL 3 toolchain record."""
    if not isinstance(toolchain, dict):
        fail("toolchain record differs from the reviewed release toolchain")
    if set(toolchain.keys()) != {"arch", "go", "openssl", "os", "runner"}:
        fail("toolchain record differs from the reviewed release toolchain")
    if (
        toolchain.get("runner") != "ubuntu-24.04"
        or toolchain.get("os") != "ubuntu-24.04"
        or toolchain.get("arch") != "x86_64"
    ):
        fail("toolchain record differs from the reviewed release toolchain")

    go_mod = pathlib.Path(__file__).resolve().parents[1] / "coordinator" / "go.mod"
    go_match = re.search(
        r"(?m)^go ([0-9]+\.[0-9]+(?:\.[0-9]+)?)$",
        go_mod.read_text(encoding="utf-8"),
    )
    if go_match is None:
        fail("coordinator/go.mod lacks a valid Go directive")
    expected_go = f"go{go_match.group(1)}"

    go_info = toolchain.get("go")
    if (
        not isinstance(go_info, dict)
        or set(go_info.keys()) != {"platform", "version"}
        or go_info.get("platform") != "linux/amd64"
        or go_info.get("version") != expected_go
    ):
        fail("toolchain record differs from the reviewed release toolchain")

    openssl_info = toolchain.get("openssl")
    openssl_ver = openssl_info.get("version") if isinstance(openssl_info, dict) else None
    if (
        not isinstance(openssl_info, dict)
        or set(openssl_info.keys()) != {"version"}
        or not isinstance(openssl_ver, str)
        or not re.fullmatch(r"OpenSSL 3\.[0-9]+\.[0-9]+ [^\r\n]+", openssl_ver)
    ):
        fail("toolchain record differs from the reviewed release toolchain")


if toolchain_profile == "linux_runtime":
    validate_linux_runtime_toolchain(toolchain)
else:
    expected_toolchain = reviewed_toolchains[toolchain_profile]
    if toolchain != expected_toolchain:
        fail("toolchain record differs from the reviewed release toolchain")

assets: dict[str, str] = {}
for value in asset_names:
    path = pathlib.Path(value)
    if not path.is_file() or path.is_symlink():
        fail(f"asset is not a regular file: {path}")
    if path.name in assets:
        fail(f"duplicate asset name: {path.name}")
    assets[path.name] = hashlib.sha256(path.read_bytes()).hexdigest()

payload = {
    "schema_version": 1,
    "repository": repository,
    "tag": tag,
    "commit": commit,
    "prerelease": prerelease_raw == "true",
    "toolchain": toolchain,
    "assets": dict(sorted(assets.items())),
}
pathlib.Path(output).write_text(
    json.dumps(payload, sort_keys=True, separators=(",", ":")) + "\n",
    encoding="utf-8",
)
