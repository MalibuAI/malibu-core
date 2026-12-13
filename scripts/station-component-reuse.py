#!/usr/bin/env python3
"""Re-publish an unchanged Pearl runtime component byte for byte.

The Pearl runtime release builds the coordinator and the gateway from one
commit, and each binary embeds the release tag, so every release changes
both. When a component's source is unchanged since the previous runtime
release, the Pearl updater should not restart it (a coordinator restart
drops every provider connection). This script decides, per component,
whether to replace the fresh build with the previous release's signed
binary:

* source digest: sha256 over the Go toolchain version, the build recipe,
  and the git tree hashes of the component directory and every local module
  it replaces (ehbp, relayblind, ss58). Equal digests mean the same source
  built by the same toolchain.
* the previous release is the newest published runtime release older than
  the new tag. Its pearl-release.json must verify against the pinned
  release-signing public key, carry the same source digest for the
  component, and the downloaded asset must match its signed sha256.

Anything unexpected keeps the fresh build (a restart is always safe). The
decision is written as KEY=VALUE lines for the release workflow:
COORDINATOR_EMBEDDED_VERSION, COORDINATOR_SOURCE_DIGEST,
GATEWAY_EMBEDDED_VERSION, GATEWAY_SOURCE_DIGEST.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

COMPONENTS = {
    "coordinator": ("coordinator-linux-amd64", ("coordinator", "ehbp", "relayblind", "ss58", "verify")),
    "gateway": ("gateway-linux-amd64", ("gateway", "ehbp", "relayblind", "ss58")),
}
# Bump when the workflow's go build recipe changes; a digest from another
# recipe never matches.
BUILD_RECIPE = "go-build:CGO_ENABLED=0;GOOS=linux;GOARCH=amd64;-mod=readonly;-trimpath;-buildvcs=true;-ldflags=-s -w -X main.version=<tag>"
BUILD_INPUT_FILES = (".github/workflows/station-runtime-release.yml",)
TAG_RE = re.compile(r"^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")


def semver(tag: str) -> tuple[int, int, int]:
    match = TAG_RE.fullmatch(tag)
    if match is None:
        raise ValueError(f"not a release tag: {tag!r}")
    return tuple(int(part) for part in match.groups())  # type: ignore[return-value]


def run(argv: list[str], *, cwd: Path | None = None) -> str:
    return subprocess.run(argv, check=True, capture_output=True, text=True, cwd=cwd).stdout


def source_digest(repo: Path, commit: str, go_version: str, directories: tuple[str, ...]) -> str:
    lines = [f"go:{go_version.strip()}", f"recipe:{BUILD_RECIPE}"]
    # The workflow holds the real build commands (flags, env, ldflags): any
    # edit to it rebuilds every component instead of trusting BUILD_RECIPE.
    for directory in (*directories, *BUILD_INPUT_FILES):
        tree = run(["git", "rev-parse", f"{commit}:{directory}"], cwd=repo).strip()
        if not re.fullmatch(r"[0-9a-f]{40,64}", tree):
            raise ValueError(f"unexpected object id for {directory}")
        lines.append(f"{directory}:{tree}")
    return hashlib.sha256(("\n".join(lines) + "\n").encode("utf-8")).hexdigest()


def previous_release_tag(repository: str, tag: str) -> str | None:
    listing = json.loads(
        run(["gh", "release", "list", "--repo", repository, "--limit", "100", "--json", "tagName,isDraft"])
    )
    current = semver(tag)
    candidates = []
    for row in listing:
        name = row.get("tagName") if isinstance(row, dict) else None
        if not isinstance(name, str) or row.get("isDraft") or not TAG_RE.fullmatch(name):
            continue
        if semver(name) < current:
            candidates.append(name)
    return max(candidates, key=semver) if candidates else None


def verified_previous_metadata(
    repository: str, previous: str, workdir: Path, public_key: Path, openssl: str
) -> dict[str, object] | None:
    try:
        run(
            [
                "gh", "release", "download", previous, "--repo", repository, "--dir", str(workdir),
                "--pattern", "pearl-release.json", "--pattern", "pearl-release.json.sig",
            ]
        )
    except subprocess.CalledProcessError:
        return None
    metadata_path = workdir / "pearl-release.json"
    signature_path = workdir / "pearl-release.json.sig"
    if not metadata_path.is_file() or not signature_path.is_file():
        return None
    verify = subprocess.run(
        [openssl, "dgst", "-sha256", "-verify", str(public_key), "-signature", str(signature_path), str(metadata_path)],
        capture_output=True,
        text=True,
    )
    if verify.returncode != 0:
        raise SystemExit(f"previous release {previous} metadata signature does not verify; refusing reuse")
    metadata = json.loads(metadata_path.read_text(encoding="utf-8"))
    if not isinstance(metadata, dict) or metadata.get("tag") != previous or metadata.get("release_lane") != "pearl_runtime":
        return None
    return metadata


def decide(args: argparse.Namespace) -> dict[str, str]:
    repo = Path(args.repo).resolve()
    output: dict[str, str] = {}
    digests = {
        name: source_digest(repo, args.commit, args.go_version, directories)
        for name, (_asset, directories) in COMPONENTS.items()
    }
    for name in COMPONENTS:
        output[f"{name.upper()}_EMBEDDED_VERSION"] = args.tag
        output[f"{name.upper()}_SOURCE_DIGEST"] = digests[name]
    if args.no_reuse:
        return output
    previous = previous_release_tag(args.repository, args.tag)
    if previous is None:
        return output
    with tempfile.TemporaryDirectory(prefix="component-reuse-") as temporary:
        workdir = Path(temporary)
        metadata = verified_previous_metadata(args.repository, previous, workdir, Path(args.public_key), args.openssl)
        if metadata is None:
            return output
        components = metadata.get("components")
        if not isinstance(components, dict):
            return output
        for name, (asset, _directories) in COMPONENTS.items():
            row = components.get(name)
            if not isinstance(row, dict) or row.get("asset") != asset:
                continue
            if row.get("source_digest") != digests[name]:
                continue
            embedded = row.get("embedded_version")
            digest = row.get("sha256")
            if (
                not isinstance(embedded, str)
                or not TAG_RE.fullmatch(embedded)
                or semver(embedded) > semver(previous)
                or not isinstance(digest, str)
                or not SHA256_RE.fullmatch(digest)
            ):
                continue
            try:
                run(["gh", "release", "download", previous, "--repo", args.repository, "--dir", str(workdir), "--pattern", asset])
            except subprocess.CalledProcessError:
                continue
            downloaded = workdir / asset
            if hashlib.sha256(downloaded.read_bytes()).hexdigest() != digest:
                raise SystemExit(f"previous release {previous} {asset} does not match its signed sha256; refusing reuse")
            destination = Path(args.assets) / asset
            shutil.copyfile(downloaded, destination)
            destination.chmod(0o755)
            output[f"{name.upper()}_EMBEDDED_VERSION"] = embedded
            print(f"reusing {asset} from {previous} (embedded {embedded}); source unchanged", file=sys.stderr)
    return output


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--tag", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--repository", required=True)
    parser.add_argument("--go-version", required=True, help="output of `go version` used for the build")
    parser.add_argument("--public-key", required=True)
    parser.add_argument("--openssl", default="openssl")
    parser.add_argument("--assets", default=".", help="directory holding the fresh component builds")
    parser.add_argument("--repo", default=".")
    parser.add_argument("--no-reuse", action="store_true", help="always publish the fresh builds")
    parser.add_argument("--output", required=True, help="file to write KEY=VALUE decisions to")
    args = parser.parse_args(argv)
    semver(args.tag)
    if not re.fullmatch(r"[0-9a-f]{40}", args.commit):
        raise SystemExit("--commit must be a full commit id")
    decisions = decide(args)
    Path(args.output).write_text("".join(f"{key}={value}\n" for key, value in sorted(decisions.items())), encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
